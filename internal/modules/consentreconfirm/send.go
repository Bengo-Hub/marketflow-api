package consentreconfirm

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/contact"
	"github.com/bengobox/marketflow-api/internal/modules/contacts"
	"github.com/bengobox/marketflow-api/internal/notifications"
)

// Job sends the queued requests: every Every, one replica (Claim, sharedcache.ClaimOnce), each
// business at most Batch a turn and DailyCap a UTC day.
type Job struct {
	Svc   *Service
	Claim func(ctx context.Context, key string, ttl time.Duration) bool
}

// Run sends until ctx ends.
func (j *Job) Run(ctx context.Context) {
	for {
		every := LoadSettings(ctx, j.Svc.DB, uuid.Nil).Every
		j.Tick(ctx)
		select {
		case <-ctx.Done():
			return
		case <-time.After(every):
		}
	}
}

// Tick is one turn.
func (j *Job) Tick(ctx context.Context) {
	s := j.Svc
	if s == nil || s.DB == nil || s.Notif == nil || s.Links == nil {
		return
	}
	every := LoadSettings(ctx, s.DB, uuid.Nil).Every
	period := s.now().Unix() / int64(every.Seconds())
	if j.Claim != nil && !j.Claim(ctx, fmt.Sprintf("marketflow:consent-reconfirm:%d", period), every) {
		return
	}
	rows, err := s.DB.QueryContext(ctx, `SELECT DISTINCT tenant_id FROM contacts WHERE metadata->'`+MetaKey+`'->>'state' = $1 LIMIT 200`, StateQueued)
	if err != nil {
		s.log().Warn("consent check: tenants", zap.Error(err))
		return
	}
	var tenants []uuid.UUID
	for rows.Next() {
		var id uuid.UUID
		if rows.Scan(&id) == nil {
			tenants = append(tenants, id)
		}
	}
	_ = rows.Close()
	for _, tid := range tenants {
		if ctx.Err() != nil {
			return
		}
		if _, err := s.SendDue(ctx, tid); err != nil {
			s.log().Warn("consent check: send", zap.String("tenant", tid.String()), zap.Error(err))
		}
	}
}

// SendDue sends one batch of a tenant's due requests within its daily cap and reports how many went.
func (s *Service) SendDue(ctx context.Context, tid uuid.UUID) (int, error) {
	set := LoadSettings(ctx, s.DB, tid)
	if !set.Enabled {
		return 0, nil
	}
	now := s.now()
	day := now.Truncate(24 * time.Hour).Format(time.RFC3339)
	var sentToday int
	cnt, err := s.DB.QueryContext(ctx, `SELECT count(*) FROM contacts WHERE tenant_id = $1 AND metadata->'`+MetaKey+`'->>'sent_at' >= $2`, tid, day)
	if err != nil {
		return 0, err
	}
	if cnt.Next() {
		_ = cnt.Scan(&sentToday)
	}
	_ = cnt.Close()
	room := min(set.Batch, set.DailyCap-sentToday)
	if room <= 0 {
		return 0, nil
	}
	rows, err := s.DB.QueryContext(ctx, `SELECT id FROM contacts WHERE tenant_id = $1 AND metadata->'`+MetaKey+`'->>'state' = $2
		AND COALESCE(metadata->'`+MetaKey+`'->>'next_at', '') <= $3 ORDER BY created_at, id LIMIT $4`,
		tid, StateQueued, now.Format(time.RFC3339), room)
	if err != nil {
		return 0, err
	}
	var ids []uuid.UUID
	for rows.Next() {
		var id uuid.UUID
		if rows.Scan(&id) == nil {
			ids = append(ids, id)
		}
	}
	_ = rows.Close()
	if len(ids) == 0 {
		return 0, nil
	}
	t, err := s.DB.Tenant.Get(ctx, tid)
	if err != nil {
		return 0, err
	}
	digits, wids := s.windows(ctx, tid)
	sent := 0
	for i, id := range ids {
		if ctx.Err() != nil {
			break
		}
		if i > 0 && set.Pause > 0 {
			s.wait(ctx, set.Pause)
		}
		c, err := s.DB.Contact.Query().Where(contact.TenantID(tid), contact.ID(id)).Only(ctx)
		if err != nil {
			continue
		}
		if s.sendOne(ctx, t, c, set, digits, wids) {
			sent++
		}
	}
	return sent, nil
}

func (s *Service) wait(ctx context.Context, d time.Duration) {
	if s.Sleep != nil {
		s.Sleep(ctx, d)
		return
	}
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}

// sendOne sends one request and records the outcome on the contact.
func (s *Service) sendOne(ctx context.Context, t *ent.Tenant, c *ent.Contact, set Settings, digits map[string]bool, wids map[uuid.UUID]bool) bool {
	now := s.now()
	queued := "metadata->'" + MetaKey + "'->>'state' = '" + StateQueued + "'"
	// An opt-out or a recorded consent since the start ends the request quietly.
	if consentRecorded(c.Metadata) || contacts.OptedOut([]*ent.Contact{c}) || (!c.SubscribedEmail && !c.SubscribedSms) {
		_, _ = s.patch(ctx, t.ID, c.ID, map[string]any{"state": StateNoChannel, "reason": "opted out or consent recorded before sending"}, queued, nil)
		return false
	}
	email := strings.ToLower(deref(c.Email))
	phone := deref(c.Phone)
	d := deref(c.PhoneSubscriberDigits)
	if d == "" {
		d = lastNine(phone)
	}
	expires := now.AddDate(0, 0, set.LinkDays)
	link := strings.TrimRight(s.AppURL, "/") + "/consent/" + s.Links.Sign(c.ID, expires)
	first := deref(c.FirstName)
	var msg notifications.Message
	switch {
	case validEmail(email):
		subject, body := EmailText(t.Name, first, "your email address", link, expires)
		msg = notifications.Message{Channel: notifications.ChannelEmail, Recipient: email, Subject: subject, Body: body}
	case phone != "" && (wids[c.ID] || (d != "" && digits[d])):
		msg = notifications.Message{Channel: notifications.ChannelWhatsApp, Recipient: phone, Body: WhatsAppText(t.Name, first, expires),
			WhatsApp: &notifications.WhatsAppRich{CTAText: "Give your answer", CTAURL: link}, PlatformDialCode: "254"}
	default:
		// The WhatsApp window closed since the start: nothing is sent, and a later start may ask
		// the person again (notAskedSQL).
		_, _ = s.patch(ctx, t.ID, c.ID, map[string]any{"state": StateNoChannel, "reason": "no email and the WhatsApp window closed"}, queued, nil)
		return false
	}
	msg.Metadata = map[string]string{"source": "marketflow", "kind": "consent_reconfirm", "contact_id": c.ID.String()}
	msg.IdempotencyKey = "consent-reconfirm-" + c.ID.String()
	if err := s.Notif.Send(ctx, t.ID.String(), msg); err != nil {
		attempts := 1
		if r, ok := c.Metadata[MetaKey].(map[string]any); ok {
			if f, ok := r["attempts"].(float64); ok {
				attempts = int(f) + 1
			}
		}
		fields := map[string]any{"attempts": attempts, "last_error": clip(err.Error(), 200)}
		if attempts >= set.MaxAttempts {
			fields["state"] = StateFailed
		} else {
			fields["next_at"] = now.Add(backoff(attempts)).Format(time.RFC3339)
		}
		_, _ = s.patch(ctx, t.ID, c.ID, fields, queued, nil)
		s.log().Warn("consent check not sent", zap.String("contact", c.ID.String()), zap.Int("attempt", attempts), zap.Error(err))
		return false
	}
	_, _ = s.patch(ctx, t.ID, c.ID, map[string]any{"state": StateSent, "channel": msg.Channel, "sent_at": now.Format(time.RFC3339),
		"expires_at": expires.Format(time.RFC3339)}, queued, nil)
	return true
}
