package worker

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/modules/activities"
	"github.com/bengobox/marketflow-api/internal/modules/contacts"
	"github.com/bengobox/marketflow-api/internal/modules/leads"
	"github.com/google/uuid"
	"github.com/nats-io/nats.go/jetstream"
	"go.uber.org/zap"
)

// The four purchase consumers below write through logActivityOnce: a redelivered event, or the
// same order, sale, appointment or payment published again, finds its earlier Activity (by
// metadata.event_id, or by type, source and external_ref) and adds nothing.

// ── Ordering consumer ──────────────────────────────────────────────────────

// OrderingOrderCreatedHandler subscribes to ordering.order.created.
// When the event contains crm_contact_id, it logs an Activity on the CRM contact.
type OrderingOrderCreatedHandler struct {
	db     *ent.Client
	svc    *activities.Service
	leads  *leads.Service
	logger *zap.Logger
}

func (h *OrderingOrderCreatedHandler) Subject() string { return "ordering.order.created" }
func (h *OrderingOrderCreatedHandler) Durable() string {
	return "marketflow-worker-crm-ordering-order"
}

func (h *OrderingOrderCreatedHandler) Handle(ctx context.Context, msg jetstream.Msg) error {
	var ev struct {
		saleTotal
		TenantID     string  `json:"tenant_id"`
		OrderID      string  `json:"order_id"`
		OrderNumber  string  `json:"order_number"`
		CRMContactID *string `json:"crm_contact_id"`
		Currency     string  `json:"currency"`
	}
	if err := json.Unmarshal(eventBody(msg.Data()), &ev); err != nil {
		return dropPoison(h.logger, msg, "decode ordering.order.created", err)
	}

	if ev.CRMContactID == nil || *ev.CRMContactID == "" {
		return nil // no CRM link — skip
	}
	if h.db == nil {
		return nil
	}

	tenantID, err := uuid.Parse(ev.TenantID)
	if err != nil {
		return dropPoison(h.logger, msg, "bad tenant_id", err)
	}
	contactID, err := uuid.Parse(*ev.CRMContactID)
	if err != nil {
		return dropPoison(h.logger, msg, "bad crm_contact_id", err)
	}

	total := ev.amount()
	body := fmt.Sprintf("Order %s placed: %s %.2f", ev.OrderNumber, ev.Currency, total)
	now := time.Now()
	source := "ordering-backend"
	logged, err := logActivityOnce(ctx, h.db, h.svc, eventIDOf(msg.Data()), h.Subject(), activities.CreateInput{
		TenantID:     tenantID,
		EntityType:   "contact",
		EntityID:     contactID,
		ActivityType: "order",
		Subject:      &ev.OrderNumber,
		Body:         &body,
		Source:       &source,
		ExternalRef:  &ev.OrderID,
		PerformedAt:  &now,
	})
	if err != nil {
		h.logger.Error("failed to log ordering activity on contact",
			zap.String("contact_id", contactID.String()),
			zap.Error(err),
		)
		return err
	}
	if logged {
		h.logger.Info("ordering activity logged on CRM contact",
			zap.String("contact_id", contactID.String()),
			zap.String("order_id", ev.OrderID),
		)
	}
	// On a redelivery too: an earlier attempt may have logged the activity and stopped here. The
	// lead comes first, since the report to the ad accounts goes by the contact's lead.
	sale := leads.Sale{Ref: "ordering:" + ev.OrderID, Source: leads.SaleOrder, Amount: total, Currency: ev.Currency, At: now, Reported: true}
	if err := recordSale(ctx, h.db, h.leads, h.logger, tenantID, contactID, sale, logged); err != nil {
		return err
	}
	queueConversion(ctx, h.db, h.logger, tenantID, contactID, sale.Ref, total, ev.Currency, "order")
	return nil
}

// ── POS sale consumer ──────────────────────────────────────────────────────

// POSSaleFinalizedHandler subscribes to pos.sale.finalized.
type POSSaleFinalizedHandler struct {
	db     *ent.Client
	svc    *activities.Service
	leads  *leads.Service
	logger *zap.Logger
}

func (h *POSSaleFinalizedHandler) Subject() string { return "pos.sale.finalized" }
func (h *POSSaleFinalizedHandler) Durable() string { return "marketflow-worker-crm-pos-sale" }

func (h *POSSaleFinalizedHandler) Handle(ctx context.Context, msg jetstream.Msg) error {
	var ev struct {
		saleTotal
		TenantID     string  `json:"tenant_id"`
		OrderID      string  `json:"order_id"`
		OrderNumber  string  `json:"order_number"`
		CRMContactID *string `json:"crm_contact_id"`
		Currency     string  `json:"currency"`
		SaleDate     string  `json:"sale_date"`
	}
	if err := json.Unmarshal(eventBody(msg.Data()), &ev); err != nil {
		return dropPoison(h.logger, msg, "decode pos.sale.finalized", err)
	}

	if ev.CRMContactID == nil || *ev.CRMContactID == "" {
		return nil
	}
	if h.db == nil {
		return nil
	}

	tenantID, err := uuid.Parse(ev.TenantID)
	if err != nil {
		return dropPoison(h.logger, msg, "bad tenant_id", err)
	}
	contactID, err := uuid.Parse(*ev.CRMContactID)
	if err != nil {
		return dropPoison(h.logger, msg, "bad crm_contact_id", err)
	}

	total := ev.amount()
	body := fmt.Sprintf("POS sale %s: %s %.2f", ev.OrderNumber, ev.Currency, total)
	at := saleDay(ev.SaleDate, time.Now())
	source := "pos-api"
	logged, err := logActivityOnce(ctx, h.db, h.svc, eventIDOf(msg.Data()), h.Subject(), activities.CreateInput{
		TenantID:     tenantID,
		EntityType:   "contact",
		EntityID:     contactID,
		ActivityType: "order",
		Subject:      &ev.OrderNumber,
		Body:         &body,
		Source:       &source,
		ExternalRef:  &ev.OrderID,
		PerformedAt:  &at,
	})
	if err != nil {
		h.logger.Error("failed to log POS sale activity",
			zap.String("contact_id", contactID.String()), zap.Error(err))
		return err
	}
	sale := leads.Sale{Ref: "pos:" + ev.OrderID, Source: leads.SalePOS, Amount: total, Currency: ev.Currency, At: at, Reported: true}
	if err := recordSale(ctx, h.db, h.leads, h.logger, tenantID, contactID, sale, logged); err != nil {
		return err
	}
	queueConversion(ctx, h.db, h.logger, tenantID, contactID, sale.Ref, total, ev.Currency, "order")
	return nil
}

// ── POS appointment consumer ───────────────────────────────────────────────

// POSAppointmentCompletedHandler subscribes to pos.appointment.completed.
type POSAppointmentCompletedHandler struct {
	db     *ent.Client
	svc    *activities.Service
	logger *zap.Logger
}

func (h *POSAppointmentCompletedHandler) Subject() string { return "pos.appointment.completed" }
func (h *POSAppointmentCompletedHandler) Durable() string {
	return "marketflow-worker-crm-pos-appointment"
}

func (h *POSAppointmentCompletedHandler) Handle(ctx context.Context, msg jetstream.Msg) error {
	var ev struct {
		TenantID      string  `json:"tenant_id"`
		AppointmentID string  `json:"appointment_id"`
		ServiceName   string  `json:"service_name"`
		CRMContactID  *string `json:"crm_contact_id"`
	}
	if err := json.Unmarshal(eventBody(msg.Data()), &ev); err != nil {
		return dropPoison(h.logger, msg, "decode pos.appointment.completed", err)
	}

	if ev.CRMContactID == nil || *ev.CRMContactID == "" {
		return nil
	}
	if h.db == nil {
		return nil
	}

	tenantID, err := uuid.Parse(ev.TenantID)
	if err != nil {
		return dropPoison(h.logger, msg, "bad tenant_id", err)
	}
	contactID, err := uuid.Parse(*ev.CRMContactID)
	if err != nil {
		return dropPoison(h.logger, msg, "bad crm_contact_id", err)
	}

	subject := fmt.Sprintf("Appointment completed: %s", ev.ServiceName)
	now := time.Now()
	source := "pos-api"
	outcome := "completed"
	_, err = logActivityOnce(ctx, h.db, h.svc, eventIDOf(msg.Data()), h.Subject(), activities.CreateInput{
		TenantID:     tenantID,
		EntityType:   "contact",
		EntityID:     contactID,
		ActivityType: "meeting",
		Subject:      &subject,
		Outcome:      &outcome,
		Source:       &source,
		ExternalRef:  &ev.AppointmentID,
		PerformedAt:  &now,
	})
	if err != nil {
		h.logger.Error("failed to log appointment activity",
			zap.String("contact_id", contactID.String()), zap.Error(err))
		return err
	}
	return nil
}

// ── Treasury payment consumer ──────────────────────────────────────────────

// TreasuryPaymentSucceededHandler subscribes to treasury.payment.succeeded. A payment for a sale at
// the till or in the online shop is left out: that sale has its own event, with its own entry.
type TreasuryPaymentSucceededHandler struct {
	db     *ent.Client
	svc    *activities.Service
	leads  *leads.Service
	logger *zap.Logger
}

func (h *TreasuryPaymentSucceededHandler) Subject() string { return "treasury.payment.succeeded" }
func (h *TreasuryPaymentSucceededHandler) Durable() string {
	return "marketflow-worker-crm-treasury-payment"
}

func (h *TreasuryPaymentSucceededHandler) Handle(ctx context.Context, msg jetstream.Msg) error {
	var ev struct {
		TenantID      string     `json:"tenant_id"`
		IntentID      string     `json:"intent_id"`
		Reference     string     `json:"reference_id"`
		CRMContactID  string     `json:"crm_contact_id"`
		CustomerEmail string     `json:"customer_email"`
		Amount        flexAmount `json:"amount"`
		Currency      string     `json:"currency"`
		Method        string     `json:"payment_method"`
		SourceService string     `json:"source_service"`
		Metadata      struct {
			CustomerPhone any `json:"customer_phone"`
		} `json:"metadata"`
	}
	if err := json.Unmarshal(eventBody(msg.Data()), &ev); err != nil {
		return dropPoison(h.logger, msg, "decode treasury.payment.succeeded", err)
	}
	if h.db == nil || strings.HasPrefix(ev.SourceService, "pos") || strings.HasPrefix(ev.SourceService, "ordering") {
		return nil
	}

	tenantID, err := uuid.Parse(ev.TenantID)
	if err != nil {
		return dropPoison(h.logger, msg, "bad tenant_id", err)
	}
	buyer := leads.Buyer{Email: ev.CustomerEmail}
	buyer.Phone, _ = ev.Metadata.CustomerPhone.(string)
	if ev.CRMContactID != "" {
		if buyer.ContactID, err = uuid.Parse(ev.CRMContactID); err != nil {
			return dropPoison(h.logger, msg, "bad crm_contact_id", err)
		}
	} else if known, err := contacts.PersonContacts(ctx, h.db, tenantID, buyer.Email, leads.PhoneKey(buyer.Phone)); err != nil {
		return fmt.Errorf("payer of a payment: %w", err)
	} else if len(known) > 0 {
		buyer.ContactID = known[0].ID
	}
	now := time.Now()
	sale := leads.Sale{Ref: "payment:" + ev.IntentID, Source: leads.SalePayment, Amount: float64(ev.Amount), Currency: ev.Currency, At: now}
	if h.leads != nil {
		if _, err := h.leads.ConvertOnSale(ctx, tenantID, buyer, sale); err != nil {
			return fmt.Errorf("payment %s: %w", ev.IntentID, err)
		}
	}
	contactID := buyer.ContactID
	if contactID == uuid.Nil {
		return nil // nobody the CRM knows
	}

	subject := fmt.Sprintf("Payment %s %.2f via %s", ev.Currency, float64(ev.Amount), ev.Method)
	body := fmt.Sprintf("Payment intent %s succeeded for reference %s", ev.IntentID, ev.Reference)
	source := "treasury-api"
	outcome := "succeeded"
	_, err = logActivityOnce(ctx, h.db, h.svc, eventIDOf(msg.Data()), h.Subject(), activities.CreateInput{
		TenantID:     tenantID,
		EntityType:   "contact",
		EntityID:     contactID,
		ActivityType: "payment",
		Subject:      &subject,
		Body:         &body,
		Outcome:      &outcome,
		Source:       &source,
		ExternalRef:  &ev.IntentID,
		PerformedAt:  &now,
	})
	if err != nil {
		h.logger.Error("failed to log payment activity",
			zap.String("contact_id", contactID.String()), zap.Error(err))
		return err
	}
	return nil
}

// flexAmount reads an amount sent as a JSON number or as a decimal string: treasury-api sends
// "1500.00" (a decimal kept exact as text), which a float64 field refused, so every payment
// event was dropped as poison.
type flexAmount float64

func (a *flexAmount) UnmarshalJSON(b []byte) error {
	s := strings.TrimSpace(strings.Trim(strings.TrimSpace(string(b)), `"`))
	if s == "" || s == "null" {
		*a = 0
		return nil
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return fmt.Errorf("amount %q: %w", s, err)
	}
	*a = flexAmount(f)
	return nil
}
