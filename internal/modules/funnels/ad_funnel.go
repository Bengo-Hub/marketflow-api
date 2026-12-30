package funnels

import (
	"context"
	"fmt"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/funnel"
)

// AdFunnelInput is what an ad knows about itself. Only these facts reach the page, so it never
// promises more than the ad does.
type AdFunnelInput struct {
	TenantID    uuid.UUID
	BriefID     uuid.UUID
	Title       string
	Offering    string
	Description string
	ImageURL    string
	Language    string // en | sw
}

// AdFunnel is the published page an ad links to.
type AdFunnel struct {
	ID   uuid.UUID `json:"id"`
	Slug string    `json:"slug"`
}

// CreateForAd publishes a lead page for a new ad: the ad's own headline and photo over a name and
// phone form. It is built from a template, so it costs nothing, and the owner can edit or archive
// it like any funnel. The slug carries part of the ad's id, so it is unique across businesses.
func (s *Service) CreateForAd(ctx context.Context, in AdFunnelInput) (AdFunnel, error) {
	headline := firstNonEmpty(in.Offering, in.Title)
	if headline == "" {
		return AdFunnel{}, fmt.Errorf("ad funnel: the ad has no title")
	}
	meta := map[string]any{"source": "ad", "brief_id": in.BriefID.String(), "headline": clipRunes(headline, 120)}
	if d := strings.TrimSpace(in.Description); d != "" {
		// The page shows the whole description; the subheadline ends at a sentence or a whole
		// word, never mid-word (2026-11-29: "...for kids and te" on live lead pages).
		meta["description"] = clipRunes(d, 4000)
		meta["subheadline"] = clipAtBoundary(d, 240)
	}
	if u, err := url.Parse(in.ImageURL); err == nil && u.Scheme == "https" && u.Host != "" {
		meta["hero_image_url"] = in.ImageURL
	}
	kind := "generic"
	if strings.TrimSpace(in.Offering) != "" {
		kind = "product_inquiry"
	}
	return s.publishNew(ctx, CreateInput{
		TenantID:   in.TenantID,
		Name:       clipRunes("Ad: "+firstNonEmpty(in.Title, headline), 120),
		Slug:       adSlug(headline, in.BriefID),
		FunnelType: &kind,
		Steps:      []map[string]any{leadForm(in.Language)},
		Metadata:   meta,
	})
}

// publishNew makes a page and publishes it.
func (s *Service) publishNew(ctx context.Context, in CreateInput) (AdFunnel, error) {
	f, err := s.Create(ctx, in)
	if ent.IsConstraintError(err) {
		// The slug carries the ad's id, so this is the same ad's page made by a post at the same time.
		f, err = s.client.Funnel.Query().Where(funnel.TenantID(in.TenantID), funnel.SlugEQ(in.Slug)).Only(ctx)
	}
	if err != nil {
		return AdFunnel{}, err
	}
	if _, err := f.Update().SetStatus("published").SetPublishedAt(time.Now()).Save(ctx); err != nil {
		return AdFunnel{}, fmt.Errorf("publish ad funnel: %w", err)
	}
	return AdFunnel{ID: f.ID, Slug: f.Slug}, nil
}

// ForAds adapts CreateForAd to creative.LeadFunnelMaker without the two packages importing
// each other.
func (s *Service) ForAds() func(ctx context.Context, tenantID, briefID uuid.UUID, title, offering, description, imageURL, language string) (uuid.UUID, string, error) {
	return func(ctx context.Context, tenantID, briefID uuid.UUID, title, offering, description, imageURL, language string) (uuid.UUID, string, error) {
		f, err := s.CreateForAd(ctx, AdFunnelInput{TenantID: tenantID, BriefID: briefID, Title: title, Offering: offering,
			Description: description, ImageURL: imageURL, Language: language})
		return f.ID, f.Slug, err
	}
}

// leadForm matches the portal's default form block.
func leadForm(language string) map[string]any {
	title, cta, name, phone := "Leave your details", "Contact me", "Name", "Phone or WhatsApp"
	if language == "sw" {
		title, cta, name, phone = "Acha maelezo yako", "Wasiliana nami", "Jina", "Simu au WhatsApp"
	}
	return map[string]any{
		"block_type": "form",
		"title":      title,
		"cta_text":   cta,
		"fields": []map[string]any{
			{"key": "first_name", "label": name, "type": "text", "required": true},
			{"key": "phone", "label": phone, "type": "tel", "required": true},
			{"key": "email", "label": "Email", "type": "email", "required": true}, // both, on every sign-up (owner, 2026-12-01)
		},
	}
}

// adSlug is the headline in link form plus six characters of the ad's id.
func adSlug(headline string, briefID uuid.UUID) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(headline) {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'):
			b.WriteRune(r)
			dash = false
		case !dash && b.Len() > 0:
			b.WriteByte('-')
			dash = true
		}
		if b.Len() >= 40 {
			break
		}
	}
	base := strings.Trim(b.String(), "-")
	if base == "" {
		base = "ad"
	}
	return base + "-" + strings.ReplaceAll(briefID.String(), "-", "")[:6]
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v = strings.TrimSpace(v); v != "" {
			return v
		}
	}
	return ""
}

// clipAtBoundary keeps at most n runes, ending at the last full sentence when one fits in the
// second half, else at the last whole word with an ellipsis.
func clipAtBoundary(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	cut := string(r[:n])
	if i := strings.LastIndexAny(cut, ".!?"); i >= len(cut)/2 {
		return strings.TrimSpace(cut[:i+1])
	}
	if i := strings.LastIndex(cut, " "); i > 0 {
		cut = cut[:i]
	}
	return strings.TrimRight(strings.TrimSpace(cut), ",;:-") + "…"
}

func clipRunes(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return strings.TrimSpace(string([]rune(s)[:n]))
}
