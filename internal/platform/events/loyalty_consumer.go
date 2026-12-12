package events

import (
	"context"
	"encoding/json"
	"time"

	eventslib "github.com/Bengo-Hub/shared-events"
	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/contact"
	"github.com/bengobox/marketflow-api/internal/modules/contacts"
	"github.com/google/uuid"
	"github.com/nats-io/nats.go"
	"go.uber.org/zap"
)

// LoyaltyConsumer subscribes to pos.loyalty.tier_upgraded and writes the new tier
// into the CRM contact's metadata so the 360° view reflects current loyalty status.
type LoyaltyConsumer struct {
	db     *ent.Client
	logger *zap.Logger
	sub    *nats.Subscription
	// hasFeature gates this OPTIONAL CRM projection (loyalty enrichment onto an existing
	// contact) by subscription entitlement. Nil → fail open. The underlying contact
	// identity is owned/synced separately and is never gated here.
	hasFeature func(ctx context.Context, tenantID, feature string) bool
}

// NewLoyaltyConsumer creates a new consumer.
func NewLoyaltyConsumer(db *ent.Client, logger *zap.Logger) *LoyaltyConsumer {
	return &LoyaltyConsumer{
		db:     db,
		logger: logger.Named("loyalty.consumer"),
	}
}

// SetFeatureGate wires the subscription entitlement check used to gate loyalty enrichment.
func (c *LoyaltyConsumer) SetFeatureGate(fn func(ctx context.Context, tenantID, feature string) bool) {
	c.hasFeature = fn
}

// entitled reports whether the tenant may receive this projection. Fails open when no
// gate is wired or tenantID is empty.
func (c *LoyaltyConsumer) entitled(ctx context.Context, tenantID, feature string) bool {
	if c.hasFeature == nil || tenantID == "" {
		return true
	}
	return c.hasFeature(ctx, tenantID, feature)
}

// Start subscribes to the loyalty tier upgrade event.
func (c *LoyaltyConsumer) Start(conn *nats.Conn) error {
	sub, err := eventslib.QueueSubscribe(c.logger, conn, "pos.loyalty.tier_upgraded", "marketflow-loyalty", c.handle)
	if err != nil {
		return err
	}
	c.sub = sub
	c.logger.Info("subscribed to pos.loyalty.tier_upgraded")
	return nil
}

// Stop drains the subscription.
func (c *LoyaltyConsumer) Stop() {
	if c.sub != nil {
		_ = c.sub.Drain()
	}
}

type loyaltyTierUpgradedPayload struct {
	AccountID     string `json:"account_id"`
	CustomerPhone string `json:"customer_phone"`
	CustomerName  string `json:"customer_name"`
	CRMContactID  string `json:"crm_contact_id"`
	OldTier       string `json:"old_tier"`
	NewTier       string `json:"new_tier"`
	LifetimePoints int   `json:"lifetime_points"`
	ProgramID     string `json:"program_id"`
}

func (c *LoyaltyConsumer) handle(msg *nats.Msg) {
	var wrapper struct {
		TenantID string          `json:"tenant_id"`
		Payload  json.RawMessage `json:"payload"`
	}
	if err := json.Unmarshal(msg.Data, &wrapper); err != nil {
		c.logger.Warn("loyalty.tier_upgraded: bad envelope", zap.Error(err))
		return
	}

	var p loyaltyTierUpgradedPayload
	if err := json.Unmarshal(wrapper.Payload, &p); err != nil {
		c.logger.Warn("loyalty.tier_upgraded: bad payload", zap.Error(err))
		return
	}

	tenantID, err := uuid.Parse(wrapper.TenantID)
	if err != nil {
		c.logger.Warn("loyalty.tier_upgraded: invalid tenant_id", zap.Error(err))
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Gate this optional CRM enrichment by entitlement. Core contact identity sync is
	// unaffected (this only annotates an existing contact's metadata). Fails open.
	if !c.entitled(ctx, wrapper.TenantID, "contact_management") {
		c.logger.Debug("loyalty.tier_upgraded: tenant lacks contact_management — skipping CRM enrichment",
			zap.String("tenant_id", wrapper.TenantID))
		return
	}

	// If the event carries a direct CRM contact ID, use it; otherwise look up by phone.
	var contactID uuid.UUID
	if p.CRMContactID != "" {
		contactID, err = uuid.Parse(p.CRMContactID)
		if err != nil {
			contactID = uuid.Nil
		}
	}

	var existing *ent.Contact
	if contactID != uuid.Nil {
		existing, err = c.db.Contact.Query().
			Where(contact.ID(contactID), contact.TenantID(tenantID)).
			First(ctx)
	}
	if existing == nil && p.CustomerPhone != "" {
		// The shared match: the phone's last nine digits on the copied column or on the linked
		// person, so 07..., 2547... and +2547... all find the customer.
		_, digits := contacts.NormalizedKeys("", p.CustomerPhone)
		if people, perr := contacts.PersonContacts(ctx, c.db, tenantID, "", digits); perr == nil && len(people) > 0 {
			existing, err = people[0], nil
		} else {
			// Rows saved before the normalised column was filled match on the raw phone.
			existing, err = c.db.Contact.Query().
				Where(contact.TenantID(tenantID), contact.PhoneEQ(p.CustomerPhone)).
				First(ctx)
		}
	}
	if existing == nil {
		c.logger.Debug("loyalty.tier_upgraded: no CRM contact found, skipping metadata update",
			zap.String("tenant_id", tenantID.String()),
			zap.String("account_id", p.AccountID),
			zap.String("crm_contact_id", p.CRMContactID))
		return
	}

	// Merge loyalty tier metadata — preserve any existing metadata fields.
	meta := make(map[string]any)
	if existing.Metadata != nil {
		for k, v := range existing.Metadata {
			meta[k] = v
		}
	}
	meta["loyalty_tier"] = p.NewTier
	meta["loyalty_lifetime_points"] = p.LifetimePoints
	meta["loyalty_tier_updated_at"] = time.Now().UTC().Format(time.RFC3339)

	_, err = existing.Update().SetMetadata(meta).Save(ctx)
	if err != nil {
		c.logger.Error("loyalty.tier_upgraded: failed to update contact metadata",
			zap.String("contact_id", existing.ID.String()),
			zap.Error(err),
		)
		return
	}

	c.logger.Info("loyalty tier updated on CRM contact",
		zap.String("contact_id", existing.ID.String()),
		zap.String("old_tier", p.OldTier),
		zap.String("new_tier", p.NewTier),
	)
}
