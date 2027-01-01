// Package adcampaigns is the unified Campaigns list (owner 2026-11-29): every campaign in the
// business's connected Google Ads, Meta and TikTok ad accounts, read live and cached, merged with
// MarketFlow's own campaign records, with one status vocabulary, a Manage link (the platform's
// owner console) and a public View link (the platform's ad library or transparency page) on
// each, a daily detail, and pause or resume for admins.
package adcampaigns

import (
	"time"

	"github.com/google/uuid"
)

// Platforms.
const (
	Google     = "google"
	Meta       = "meta"
	TikTok     = "tiktok"
	MarketFlow = "marketflow" // a MarketFlow record not (yet) running on a platform: a draft, organic or manual
)

// Statuses, one vocabulary over the platforms' own words (kept in PlatformStatus).
const (
	StatusActive        = "active"
	StatusPaused        = "paused"
	StatusInReview      = "in_review"
	StatusNotDelivering = "not_delivering"
	StatusCompleted     = "completed"
	StatusRemoved       = "removed"
	StatusDraft         = "draft"
	StatusFailed        = "failed"
)

// Row is one campaign on the list.
type Row struct {
	// Key identifies the row: <platform>:<connected account id>:<platform campaign id>, or
	// marketflow:<campaign uuid> for a MarketFlow-only record.
	Key            string     `json:"key"`
	Platform       string     `json:"platform"`
	AccountID      string     `json:"account_id,omitempty"`
	AccountName    string     `json:"account_name,omitempty"`
	ExternalID     string     `json:"external_id,omitempty"`
	CampaignID     *uuid.UUID `json:"campaign_id,omitempty"` // MarketFlow's record, when it has one
	MadeInMF       bool       `json:"made_in_marketflow"`
	Name           string     `json:"name"`
	Status         string     `json:"status"`
	PlatformStatus string     `json:"platform_status,omitempty"`
	// StatusReasons are the platform's own reasons a campaign is limited or not serving.
	StatusReasons []string `json:"status_reasons,omitempty"`
	// StatusCodes are the same reasons as the platform's codes; Fixes says for each, in plain
	// words, what it means and what to do (the detail adds what the settings show).
	StatusCodes []string `json:"status_codes,omitempty"`
	Fixes       []Fix    `json:"fixes,omitempty"`
	Objective   string   `json:"objective,omitempty"`
	Currency    string   `json:"currency,omitempty"`
	DailyBudget float64  `json:"daily_budget,omitempty"`
	Impressions int64    `json:"impressions"`
	Clicks      int64    `json:"clicks"`
	Conversions float64  `json:"conversions"`
	// ResultsAre says what the conversions are ("WhatsApp chats"), for a boost MarketFlow launched.
	ResultsAre string  `json:"results_are,omitempty"`
	Spend      float64 `json:"spend"`
	Leads      int     `json:"leads"` // MarketFlow leads attributed to the campaign
	StartDate  string  `json:"start_date,omitempty"`
	EndDate    string  `json:"end_date,omitempty"`
	// ManageURL opens the campaign in the platform's owner console; ViewURL is the public page
	// people can see (ad library, transparency centre), safe to share.
	ManageURL string `json:"manage_url,omitempty"`
	ViewURL   string `json:"view_url,omitempty"`
	CanToggle bool   `json:"can_toggle"`
}

// addUp makes the row's totals the sum of its days, read just now, while the row comes from a stored
// read up to half an hour old: the page then showed 17 clicks above and 20 below (owner, 2027-01-01).
// Views, clicks, results and spend add up over days; reach would not, and is not here. No days leave
// the row as it was.
func (r *Row) addUp(days []Day) bool {
	if len(days) == 0 {
		return false
	}
	r.Impressions, r.Clicks, r.Conversions, r.Spend = 0, 0, 0, 0
	for _, d := range days {
		r.Impressions += d.Impressions
		r.Clicks += d.Clicks
		r.Conversions += d.Conversions
		r.Spend += d.Spend
	}
	return true
}

// Day is one day's results.
type Day struct {
	Date        string  `json:"date"`
	Impressions int64   `json:"impressions"`
	Clicks      int64   `json:"clicks"`
	Conversions float64 `json:"conversions"`
	Spend       float64 `json:"spend"`
}

// SourceState says how one ad account's read went.
type SourceState struct {
	Platform    string    `json:"platform"`
	AccountID   string    `json:"account_id"`
	AccountName string    `json:"account_name"`
	ReadAt      time.Time `json:"read_at"`
	Error       string    `json:"error,omitempty"`
}
