package consentreconfirm

import (
	"context"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/contact"
	"github.com/bengobox/marketflow-api/internal/modules/contacts"
)

// PublicRequest is what the confirm page shows: the business, the person's first name, the
// channel the request went on, and whether an answer was already recorded.
type PublicRequest struct {
	Business  string `json:"business"`
	FirstName string `json:"first_name,omitempty"`
	Channel   string `json:"channel"`
	Answered  bool   `json:"answered"`
	Answer    string `json:"answer,omitempty"`
	ExpiresAt string `json:"expires_at,omitempty"`
}

// open reads the contact behind a token; only a contact that was sent a request has a page.
func (s *Service) open(ctx context.Context, token string) (*ent.Contact, *ent.Tenant, map[string]any, error) {
	id, err := s.Links.Open(token)
	if err != nil {
		return nil, nil, nil, ErrLink
	}
	c, err := s.DB.Contact.Query().Where(contact.ID(id)).Only(ctx)
	if err != nil {
		return nil, nil, nil, ErrLink
	}
	r, _ := c.Metadata[MetaKey].(map[string]any)
	state, _ := r["state"].(string)
	if state != StateSent && state != StateAnswered {
		return nil, nil, nil, ErrLink
	}
	t, err := s.DB.Tenant.Get(ctx, c.TenantID)
	if err != nil {
		return nil, nil, nil, ErrLink
	}
	return c, t, r, nil
}

// View is the page's read; it changes nothing (a mail scanner opening the link never answers).
func (s *Service) View(ctx context.Context, token string) (PublicRequest, error) {
	c, t, r, err := s.open(ctx, token)
	if err != nil {
		return PublicRequest{}, err
	}
	out := PublicRequest{Business: t.Name, FirstName: deref(c.FirstName)}
	out.Channel, _ = r["channel"].(string)
	out.ExpiresAt, _ = r["expires_at"].(string)
	if a, _ := r["answer"].(string); a != "" {
		out.Answered, out.Answer = true, a
	}
	return out, nil
}

// SourceFor is the consent source a yes records: "reconfirmed_2026_12".
func SourceFor(at time.Time) string {
	return "reconfirmed_" + at.UTC().Format("2006_01")
}

// Answer records the person's choice once. Yes records the consent source, time and channel (the
// opt-in flags stay as they are, so a person who unsubscribed meanwhile stays unsubscribed). No
// records an opt-out on email and phone, which turns the flags off on every contact of the person.
func (s *Service) Answer(ctx context.Context, token, answer string) (PublicRequest, error) {
	answer = strings.ToLower(strings.TrimSpace(answer))
	if answer != "yes" && answer != "no" {
		return PublicRequest{}, ErrLink
	}
	c, t, r, err := s.open(ctx, token)
	if err != nil {
		return PublicRequest{}, err
	}
	if a, _ := r["answer"].(string); a != "" {
		return PublicRequest{}, ErrAnswered
	}
	now := s.now()
	channel, _ := r["channel"].(string)
	fields := map[string]any{"state": StateAnswered, "answer": answer, "answered_at": now.Format(time.RFC3339)}
	var top map[string]any
	if answer == "yes" {
		top = map[string]any{"consent_source": SourceFor(now), "consent_at": now.Format(time.RFC3339), "consent_channel": channel}
	}
	// Single use: only a request still waiting for its answer is changed.
	ok, err := s.patch(ctx, c.TenantID, c.ID, fields,
		"metadata->'"+MetaKey+"'->>'state' = '"+StateSent+"' AND NOT jsonb_exists(metadata->'"+MetaKey+"', 'answer')", top)
	if err != nil {
		return PublicRequest{}, err
	}
	if !ok {
		return PublicRequest{}, ErrAnswered
	}
	if answer == "no" {
		if err := s.optOut(ctx, c); err != nil {
			s.log().Warn("consent check: opt-out", zap.String("contact", c.ID.String()), zap.Error(err))
		}
	}
	if _, err := s.DB.AuditLog.Create().SetTenantID(c.TenantID).SetScope("tenant").SetEvent(EventAnswered).SetActor("consent_link").
		SetSubjectType("contact").SetSubjectID(c.ID).
		SetPayload(map[string]any{"answer": answer, "channel": channel, "run": r["run"]}).Save(ctx); err != nil {
		s.log().Warn("consent check audit", zap.Error(err))
	}
	return PublicRequest{Business: t.Name, FirstName: deref(c.FirstName), Channel: channel, Answered: true, Answer: answer}, nil
}

// optOut records a No as an opt-out on the person's email and phone (all their contacts and leads).
func (s *Service) optOut(ctx context.Context, c *ent.Contact) error {
	at := s.now().Format(time.RFC3339)
	if e := strings.ToLower(deref(c.Email)); e != "" {
		if err := contacts.MarkOptedOut(ctx, s.DB, c.TenantID, "email", e, at); err != nil {
			return err
		}
		if _, err := s.DB.Contact.Update().Where(contact.TenantID(c.TenantID), contact.EmailNormalized(e)).SetSubscribedEmail(false).Save(ctx); err != nil {
			return err
		}
	}
	d := deref(c.PhoneSubscriberDigits)
	if d == "" {
		d = lastNine(deref(c.Phone))
	}
	if d != "" {
		if err := contacts.MarkOptedOut(ctx, s.DB, c.TenantID, "phone", d, at); err != nil {
			return err
		}
		if _, err := s.DB.Contact.Update().Where(contact.TenantID(c.TenantID), contact.PhoneSubscriberDigits(d)).SetSubscribedSms(false).Save(ctx); err != nil {
			return err
		}
	}
	// The contact itself, whatever its stored keys say.
	return s.DB.Contact.Update().Where(contact.ID(c.ID)).SetSubscribedEmail(false).SetSubscribedSms(false).Exec(ctx)
}
