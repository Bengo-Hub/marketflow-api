package campaigns

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/modules/customerrecap"
)

// The customers' Year in Review (plan 2026-12-24): each customer who bought from the business
// that year gets a link to their own page, by SMS or email, through the same broadcast engine as
// an SMS campaign. The reach endpoint narrows the audience to the customers with a year to show
// and adds each one's link ({link}); consent, opt-outs, pacing, credits and the tenant's
// approval are the engine's, as for every campaign send.

var (
	// ErrRecapOff is a deploy without the link signing key: no link could be made.
	ErrRecapOff = errors.New("customer Year in Review links are not configured")
	// ErrRecapSeason is a year whose sends are not open now: the launcher's season, 1 December to
	// 31 January unless the platform's RECAP_DEFAULTS moves it.
	ErrRecapSeason = errors.New("year in review sends are open only in its season, from 1 December to the end of January")
	// ErrRecapNoLink is a message without {link}, so the customer would get no page.
	ErrRecapNoLink = errors.New("each message must carry {link}, the customer's own page")
	// ErrRecapChannel is a channel the links do not go out on.
	ErrRecapChannel = errors.New("year in review links go out by sms, email or whatsapp")
	// ErrRecapWhatsApp is a WhatsApp send before its template is approved (no template is set).
	ErrRecapWhatsApp = errors.New("whatsapp year in review sends open once Meta approves their template; send by sms or email for now")
)

// RecapChannels are the channels a send uses when it names none. WhatsApp is chosen on purpose,
// since it spends WhatsApp credits and needs the approved template.
var RecapChannels = []string{"sms", "email"}

// recapWhatsAppParams fill the template's {{1}} and {{2}}; its URL button takes the person's link.
var recapWhatsAppParams = []string{"first_name", "sender_name"}

// WithRecapWhatsApp sets the approved WhatsApp template for recap links; empty keeps WhatsApp off.
func (s *Service) WithRecapWhatsApp(template string) *Service {
	s.recapWhatsApp = strings.TrimSpace(template)
	return s
}

// RecapOptions is what the send dialog may offer now.
type RecapOptions struct {
	Year     int      `json:"year,omitempty"`
	Open     bool     `json:"open"`
	Channels []string `json:"channels"`
}

// RecapOptions are this season's year, whether sends are open, and the channels on offer.
func (s *Service) RecapOptions(now time.Time) RecapOptions {
	year, open := customerrecap.SeasonYear(now)
	out := RecapOptions{Open: open && s.recapLinks, Channels: []string{"sms", "email"}}
	if open {
		out.Year = year
	}
	if s.recapWhatsApp != "" {
		out.Channels = append(out.Channels, "whatsapp")
	}
	return out
}

// SendRecapInput is a campaign's Year in Review send.
type SendRecapInput struct {
	TenantID     uuid.UUID
	CampaignID   uuid.UUID
	SegmentID    *uuid.UUID
	Year         int      // 0 is the season's year
	Channels     []string // sms, email; empty is both
	SMS          string   // empty is DefaultRecapSMS
	EmailSubject string   // empty is DefaultRecapEmail's
	EmailBody    string
	RequestedBy  string
}

// WithRecapLinks says the customers' recap links can be signed (the key is set).
func (s *Service) WithRecapLinks(ok bool) *Service {
	s.recapLinks = ok
	return s
}

// DefaultRecapSMS is the SMS text. The year is written in, not {year}: in January {year} would
// be the new year, not the one the page is about.
func DefaultRecapSMS(year int) string {
	return fmt.Sprintf("Hi {first_name}, your %d with {business_name} is ready. See it here: {link}", year)
}

// DefaultRecapEmail is the email subject and body.
func DefaultRecapEmail(year int) (subject, body string) {
	return fmt.Sprintf("Your %d with {business_name}", year),
		fmt.Sprintf("Hi {first_name},\n\nThank you for choosing us in %d. We put your year with us on one page: "+
			"what you came back for, your busiest month and more.\n\nSee your year: {link}\n\nSee you in %d.", year, year+1)
}

// SendRecapResult is the broadcast the send became, and the year it is about.
type SendRecapResult struct {
	SendSMSResult
	Year int
}

// SendRecap hands a campaign's Year in Review send to the broadcast engine.
func (s *Service) SendRecap(ctx context.Context, in SendRecapInput) (*SendRecapResult, error) {
	if !s.recapLinks {
		return nil, ErrRecapOff
	}
	season, open := customerrecap.SeasonYear(time.Now())
	if in.Year == 0 {
		in.Year = season
	}
	if !open || in.Year != season {
		return nil, ErrRecapSeason
	}
	channels, content, err := recapContent(in, s.recapWhatsApp)
	if err != nil {
		return nil, err
	}
	audience := map[string]any{"type": "tenant_customers", "recap_year": in.Year}
	if in.SegmentID != nil {
		audience["segment_id"] = in.SegmentID.String()
	}
	res, err := s.handOff(ctx, in.TenantID, in.CampaignID, in.RequestedBy, "year_recap", func(camp *ent.Campaign) map[string]any {
		return map[string]any{
			"title":    camp.Name,
			"kind":     "marketing",
			"channels": channels,
			"content":  content,
			"audience": audience,
		}
	})
	if err != nil {
		return nil, err
	}
	return &SendRecapResult{SendSMSResult: *res, Year: in.Year}, nil
}

// recapContent is each channel's message. WhatsApp sends waTemplate (empty refuses it): no text
// of its own, and the link goes on its "See your year" button (link_path).
func recapContent(in SendRecapInput, waTemplate string) ([]string, map[string]any, error) {
	channels := in.Channels
	if len(channels) == 0 {
		channels = RecapChannels
	}
	seen := map[string]bool{}
	out := make([]string, 0, len(channels))
	content := map[string]any{}
	for _, ch := range channels {
		ch = strings.ToLower(strings.TrimSpace(ch))
		if seen[ch] {
			continue
		}
		seen[ch] = true
		switch ch {
		case "sms":
			body := strings.TrimSpace(in.SMS)
			if body == "" {
				body = DefaultRecapSMS(in.Year)
			}
			if !strings.Contains(body, "{link}") {
				return nil, nil, ErrRecapNoLink
			}
			content["sms"] = map[string]any{"body": body}
		case "email":
			subject, body := DefaultRecapEmail(in.Year)
			if v := strings.TrimSpace(in.EmailSubject); v != "" {
				subject = v
			}
			if v := strings.TrimSpace(in.EmailBody); v != "" {
				body = v
			}
			if !strings.Contains(body, "{link}") {
				return nil, nil, ErrRecapNoLink
			}
			content["email"] = map[string]any{"subject": subject, "body": body}
		case "whatsapp":
			if waTemplate == "" {
				return nil, nil, ErrRecapWhatsApp
			}
			content["whatsapp"] = map[string]any{"template": waTemplate, "params": recapWhatsAppParams, "buttons": []string{"link_path"}}
		default:
			return nil, nil, ErrRecapChannel
		}
		out = append(out, ch)
	}
	return out, content, nil
}
