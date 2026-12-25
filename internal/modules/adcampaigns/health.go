package adcampaigns

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/platform/adhealth"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
)

// resultsVia names how MarketFlow reports leads to each platform, for the no-results fix.
var resultsVia = map[string]string{
	Google: "offline conversions",
	Meta:   "the Conversions API",
	TikTok: "its pixel (Events API)",
}

// resultFixes reads one campaign's daily results with the shared ad-health rules: fatigue,
// learning that never ends, clicks without results and a campaign that stopped showing. They
// apply to every platform the same way; only the learning check is Meta and TikTok's, because
// Google reports its own.
func (s *Service) resultFixes(ctx context.Context, tid uuid.UUID, row Row, days []Day, from time.Time) []Fix {
	in := adhealth.Input{
		Platform:   platformName(row.Platform),
		Currency:   row.Currency,
		Active:     row.Status == StatusActive,
		Learns:     row.Platform == Meta || row.Platform == TikTok,
		Explained:  hasBlocking(row.Fixes),
		ResultsVia: resultsVia[row.Platform],
		From:       from,
		Now:        s.now(),
	}
	for _, d := range days {
		in.Days = append(in.Days, adhealth.Day{Date: d.Date, Impressions: d.Impressions, Clicks: d.Clicks, Results: d.Conversions, Spend: d.Spend})
	}
	t := adhealth.Defaults
	if s.db != nil {
		t = adhealth.ThresholdsFrom(svcconfig.Object(ctx, s.db, tid, adhealth.SettingKey))
	}
	found := adhealth.Check(in, t)
	out := make([]Fix, 0, len(found))
	for _, f := range found {
		fix := Fix{Code: f.Code, Severity: f.Severity, Title: f.Title, Fix: f.Fix}
		if f.Severity != sevInfo && row.ManageURL != "" {
			fix.Link, fix.LinkLabel = row.ManageURL, "Open in "+platformName(row.Platform)
		}
		out = append(out, fix)
	}
	return out
}

func hasBlocking(fs []Fix) bool {
	for _, f := range fs {
		if f.Severity == sevBlocking {
			return true
		}
	}
	return false
}
