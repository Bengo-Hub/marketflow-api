package funnels

import (
	"context"
	"fmt"
	"net/url"
	"strings"

	"github.com/google/uuid"
)

// MetaAdCampaign is the metadata key that ties a lead page to one ad campaign: "google:24670014387".
const MetaAdCampaign = "ad_campaign"

// CampaignFunnelInput is the lead page of an ad campaign that was made on the platform itself, so it
// has no brief here. Only facts of the business reach the page.
type CampaignFunnelInput struct {
	TenantID uuid.UUID
	// Platform and CampaignID name the campaign (google, 24670014387); Campaign is its own name, used
	// as the owner's label only.
	Platform, CampaignID, Campaign string
	Headline, Subheadline          string
	// Description may hold lines; the page shows those that start with "- " as a list.
	Description string
	ImageURL    string
	Language    string // en | sw
}

// CreateForCampaign publishes a lead page for a running campaign: its headline and what it sells over
// a name and phone form. It is built from a template, so it costs nothing, and the owner can edit or
// archive it like any funnel. Asked twice for one campaign it answers the same page.
//
// The name does not start with "Ad: ": the portal sends those pages of a Forever distributor to
// their profile page, and this one must open.
func (s *Service) CreateForCampaign(ctx context.Context, in CampaignFunnelInput) (AdFunnel, error) {
	headline := clipRunes(in.Headline, 120)
	if headline == "" || in.Platform == "" || in.CampaignID == "" {
		return AdFunnel{}, fmt.Errorf("campaign funnel: a headline and a campaign are needed")
	}
	ref := in.Platform + ":" + in.CampaignID
	meta := map[string]any{"source": "ad", MetaAdCampaign: ref, "headline": headline}
	if d := strings.TrimSpace(in.Subheadline); d != "" {
		meta["subheadline"] = clipAtBoundary(d, 240)
	}
	if d := strings.TrimSpace(in.Description); d != "" {
		meta["description"] = d
	}
	if u, err := url.Parse(in.ImageURL); err == nil && u.Scheme == "https" && u.Host != "" {
		meta["hero_image_url"] = in.ImageURL
	}
	kind := "product_inquiry"
	id := uuid.NewSHA1(uuid.NameSpaceOID, []byte("marketflow:campaign-page:"+in.TenantID.String()+":"+ref))
	label := strings.ToUpper(in.Platform[:1]) + in.Platform[1:]
	return s.publishNew(ctx, CreateInput{
		TenantID:   in.TenantID,
		Name:       clipRunes(label+" ad: "+firstNonEmpty(in.Campaign, headline), 120),
		Slug:       adSlug(headline, id),
		FunnelType: &kind,
		Steps:      []map[string]any{leadForm(in.Language)},
		Metadata:   meta,
	})
}
