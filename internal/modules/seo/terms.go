// Package seo is growth plan Phase 6 (owner, 2026-12-07): what search engines and Google's
// Business Profile say about a tenant, read in MarketFlow. Search Console results are read by the
// daily worker into tenant metadata; the Business Profile is read through ordering-backend, which
// keeps the Google token (integrations/gbp). Plan data is subscriptions-api's: every route here
// is gated by the plan feature decision 272 names.
package seo

import (
	"context"
	"encoding/json"
	"time"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
	enttenant "github.com/bengobox/marketflow-api/internal/ent/tenant"
)

// Plan features (subscriptions-api catalogue, decision 272).
const (
	FeatureSearchInsights  = "marketflow_search_insights"  // every plan: search terms and the profile's numbers
	FeatureGBPPosts        = "marketflow_gbp_posts"        // every plan: approved posts to the Business Profile
	FeatureReviewAutoreply = "marketflow_review_autoreply" // Growth and up: 4 and 5 star replies sent by Vera
	FeatureProfileAutosync = "marketflow_profile_autosync" // Growth and up: profile differences applied by themselves
	FeatureSearchTermsAds  = "marketflow_search_terms_ads" // Growth and up: search terms as ad search themes
)

// SearchConsoleMetaKey is the tenant metadata key the daily Search Console read writes.
const SearchConsoleMetaKey = "search_console"

// SearchTermsSummary is what a tenant's metadata holds after the daily read.
type SearchTermsSummary struct {
	UpdatedAt time.Time    `json:"updated_at"`
	Start     string       `json:"start"`
	End       string       `json:"end"`
	Property  string       `json:"property"`
	Terms     []SearchTerm `json:"terms"`
}

// SearchTerm is one query summed over the tenant's pages.
type SearchTerm struct {
	Query       string  `json:"query"`
	Page        string  `json:"page"` // the page with the most impressions for it
	Clicks      float64 `json:"clicks"`
	Impressions float64 `json:"impressions"`
	CTR         float64 `json:"ctr"`
	Position    float64 `json:"position"` // impression-weighted average
}

// ReadTerms is the tenant's last summary; nil when the daily read has written none yet.
func ReadTerms(ctx context.Context, db *ent.Client, tid uuid.UUID) (*SearchTermsSummary, error) {
	t, err := db.Tenant.Query().Where(enttenant.ID(tid)).Select(enttenant.FieldMetadata).Only(ctx)
	if err != nil {
		return nil, err
	}
	raw, ok := t.Metadata[SearchConsoleMetaKey]
	if !ok || raw == nil {
		return nil, nil
	}
	b, err := json.Marshal(raw)
	if err != nil {
		return nil, err
	}
	var s SearchTermsSummary
	if err := json.Unmarshal(b, &s); err != nil {
		return nil, err
	}
	return &s, nil
}
