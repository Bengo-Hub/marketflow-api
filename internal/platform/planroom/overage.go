package planroom

import (
	"context"
	"fmt"
	"strings"
	"time"

	sharedcache "github.com/Bengo-Hub/cache"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/middleware"
	"github.com/bengobox/marketflow-api/internal/modules/rbac"
	"github.com/bengobox/marketflow-api/internal/notifications"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
)

// MetaOverLimit is the metadata key set on a lead or contact kept past the plan's limit (owner,
// 2026-12-02: data from forms, ads, bookings and POS or ordering sync is never lost). Its value is
// the limit key (max_leads, max_contacts).
const MetaOverLimit = "over_plan_limit"

// KeyLeadsMode is how max_leads holds at the limit (service_config, platform row with a tenant
// override): ModeWarnPublic (the default) refuses only leads entered by hand and keeps every lead
// from a public form, an ad, a booking or a sync, telling the owner once a period; ModeBlockAll
// refuses every new lead.
const (
	KeyLeadsMode   = "plan.max_leads.mode"
	ModeWarnPublic = "warn_public"
	ModeBlockAll   = "block_all"
)

// Overage reads whether a tenant is at a plan limit and tells its admins, once per billing period,
// when something was kept past it. Plan numbers are subscriptions-api's (Limit); the counts are
// MarketFlow's (Count). Every check fails open.
type Overage struct {
	DB          *ent.Client
	Limit       func(ctx context.Context, tenantID, key string) (n int, has, known bool)
	PeriodStart PeriodStart
	Count       map[string]middleware.PlanCounter
	// Claim takes a fleet-wide one-time key (sharedcache.ClaimOnce); nil sends every time.
	Claim func(ctx context.Context, key string, ttl time.Duration) bool
	Notif interface {
		Send(ctx context.Context, tenantID string, msg notifications.Message) error
	}
	Logger *zap.Logger
	Now    func() time.Time
}

// State is a tenant's standing against one limit. Limit is -1 when there is none to hold to.
type State struct {
	Limit int
	Used  int
}

// Over reports whether the tenant has no room left.
func (s State) Over() bool { return s.Limit >= 0 && s.Used >= s.Limit }

// Left is how many more fit (-1: no limit).
func (s State) Left() int {
	if s.Limit < 0 {
		return -1
	}
	return max(0, s.Limit-s.Used)
}

// Standing reads the tenant's limit and count for key. No plan, no such key, -1, an unreadable
// snapshot or a failed count all mean no limit.
func (o *Overage) Standing(ctx context.Context, tenantID uuid.UUID, key string) State {
	none := State{Limit: -1}
	if o == nil || o.Limit == nil {
		return none
	}
	count, ok := o.Count[key]
	if !ok {
		return none
	}
	n, has, known := o.Limit(ctx, tenantID.String(), key)
	if !known || !has || n < 0 {
		return none
	}
	used, err := count(ctx, tenantID)
	if err != nil {
		if o.Logger != nil {
			o.Logger.Warn("plan limit count failed, allowing", zap.String("limit", key), zap.Error(err))
		}
		return none
	}
	return State{Limit: n, Used: used}
}

// LeadsMode is the tenant's (else the platform's) KeyLeadsMode, ModeWarnPublic when unset.
func (o *Overage) LeadsMode(ctx context.Context, tenantID uuid.UUID) string {
	if o == nil || o.DB == nil {
		return ModeWarnPublic
	}
	if strings.EqualFold(strings.TrimSpace(svcconfig.Value(ctx, o.DB, tenantID, KeyLeadsMode)), ModeBlockAll) {
		return ModeBlockAll
	}
	return ModeWarnPublic
}

// periodTag names the tenant's current billing period, so an alert goes once per period; without
// a known period it is the calendar month.
func (o *Overage) periodTag(ctx context.Context, tenantID uuid.UUID) string {
	if o.PeriodStart != nil {
		if at, ok := o.PeriodStart(ctx, tenantID.String()); ok {
			return at.UTC().Format("2006-01-02T15")
		}
	}
	now := time.Now
	if o.Now != nil {
		now = o.Now
	}
	return now().UTC().Format("2006-01")
}

// limitNouns names what each limit counts, for the alert.
var limitNouns = map[string]string{MaxLeads: "leads this billing period", MaxContacts: "contacts"}

// AlertText is the owner's email about a limit passed: what was kept and how to get more room.
func AlertText(key string, limit int, kept string) (subject, body string) {
	noun := limitNouns[key]
	if noun == "" {
		noun = strings.ReplaceAll(strings.TrimPrefix(key, "max_"), "_", " ")
	}
	subject = fmt.Sprintf("Your MarketFlow plan limit of %d %s is reached", limit, noun)
	var b strings.Builder
	fmt.Fprintf(&b, "Your MarketFlow plan includes %d %s, and you have reached it.\n\n", limit, noun)
	if kept != "" {
		b.WriteString(kept + "\n\n")
	}
	b.WriteString("Upgrade your plan in MarketFlow under Plan and credits for more room.")
	if key == MaxLeads {
		b.WriteString(" The lead count starts again when your next billing period begins.")
	}
	return subject, b.String()
}

// Alert emails the tenant's admins that key was passed, at most once per billing period.
func (o *Overage) Alert(ctx context.Context, tenantID uuid.UUID, key string, limit int, kept string) {
	if o == nil || o.Notif == nil || o.DB == nil {
		return
	}
	tag := o.periodTag(ctx, tenantID)
	once := "mf:plan-limit:" + tenantID.String() + ":" + key + ":" + tag
	if o.Claim != nil && !o.Claim(ctx, once, 40*24*time.Hour) {
		return
	}
	emails, err := rbac.TenantAdminEmails(ctx, o.DB, tenantID, rbac.NoticeRoles)
	if err != nil || len(emails) == 0 {
		return
	}
	subject, body := AlertText(key, limit, kept)
	for _, email := range emails {
		if err := o.Notif.Send(ctx, tenantID.String(), notifications.Message{
			Channel: notifications.ChannelEmail, Recipient: email, Subject: subject, Body: body,
			Metadata:       map[string]string{"source": "marketflow", "kind": "plan_limit_reached", "limit": key},
			IdempotencyKey: "plan-limit-" + tenantID.String() + "-" + key + "-" + tag + "-" + email,
		}); err != nil && o.Logger != nil {
			o.Logger.Warn("plan limit alert not sent", zap.String("tenant", tenantID.String()), zap.String("limit", key), zap.Error(err))
		}
	}
}

// AlertLater sends Alert in the background, so the request that kept the data does not wait.
func (o *Overage) AlertLater(tenantID uuid.UUID, key string, limit int, kept string) {
	if o == nil {
		return
	}
	go func() {
		defer sharedcache.Recover(o.Logger, "plan limit alert", zap.String("tenant", tenantID.String()), zap.String("limit", key))
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		o.Alert(ctx, tenantID, key, limit, kept)
	}()
}

// LeadLimit holds new leads to max_leads (leads.LeadLimit): a lead entered by hand is refused at
// the limit; one from a form, an ad, a booking or a sync is kept and flagged in ModeWarnPublic and
// refused in ModeBlockAll. Either way the owner hears once a period.
type LeadLimit struct{ O *Overage }

// NewLead implements leads.LeadLimit.
func (l LeadLimit) NewLead(ctx context.Context, tenantID uuid.UUID, manual bool) (block, over bool, limit int) {
	st := l.O.Standing(ctx, tenantID, MaxLeads)
	if !st.Over() {
		return false, false, st.Limit
	}
	if manual {
		return true, true, st.Limit
	}
	if l.O.LeadsMode(ctx, tenantID) == ModeBlockAll {
		l.O.AlertLater(tenantID, MaxLeads, st.Limit,
			"New leads from your forms, ads and bookings are being turned away until your next billing period begins.")
		return true, true, st.Limit
	}
	return false, true, st.Limit
}

// Kept implements leads.LeadLimit.
func (l LeadLimit) Kept(tenantID uuid.UUID, limit int) {
	l.O.AlertLater(tenantID, MaxLeads, limit,
		"New leads from your forms, ads, bookings and connected apps are still saved, marked as over your plan limit, so you lose nobody. Leads entered by hand wait until your next billing period begins.")
}

// ContactLimit is contacts.ContactLimit on an Overage.
type ContactLimit struct{ O *Overage }

// Standing implements contacts.ContactLimit.
func (c ContactLimit) Standing(ctx context.Context, tenantID uuid.UUID) (limit, used int) {
	st := c.O.Standing(ctx, tenantID, MaxContacts)
	return st.Limit, st.Used
}

// Kept implements contacts.ContactLimit.
func (c ContactLimit) Kept(tenantID uuid.UUID, limit int) {
	c.O.AlertLater(tenantID, MaxContacts, limit,
		"Customers from your POS, online orders, leads and connected apps are still saved, marked as over your plan limit, so you lose nobody. Adding or importing contacts by hand is paused.")
}
