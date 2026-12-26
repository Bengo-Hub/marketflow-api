package adcampaigns

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/platform/adhealth"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
)

// resultsVia names how MarketFlow reports leads to each platform, for the no-results fix.
var resultsVia = map[string]string{
	Google: "offline conversions",
	Meta:   "the Conversions API",
	TikTok: "its pixel (Events API)",
}

// frequencyReader is a source that reports reach: the average views per person over a window.
type frequencyReader interface {
	Frequency(ctx context.Context, acc *ent.ConnectedAccount, externalID string, from, to time.Time) (float64, error)
}

// Frequency reads a Meta campaign's views per person over the window.
func (s metaSource) Frequency(ctx context.Context, acc *ent.ConnectedAccount, externalID string, from, to time.Time) (float64, error) {
	tok, err := s.token(ctx, acc)
	if err != nil {
		return 0, err
	}
	return s.client.CampaignFrequency(ctx, tok, externalID, from, to)
}

// weekFrequency is the campaign's views per person over the last 7 full days, 0 when its source
// does not report reach, it is not running, or the read fails (best effort, like Diagnose).
func (s *Service) weekFrequency(ctx context.Context, src Source, acc *ent.ConnectedAccount, row Row) float64 {
	fr, ok := src.(frequencyReader)
	if !ok || row.Status != StatusActive {
		return 0
	}
	yesterday := s.now().UTC().AddDate(0, 0, -1)
	f, err := fr.Frequency(ctx, acc, row.ExternalID, yesterday.AddDate(0, 0, -6), yesterday)
	if err != nil {
		return 0
	}
	return f
}

// resultFixes reads one campaign's daily results with the shared ad-health rules: fatigue,
// frequency, learning that never ends, clicks without results and a campaign that stopped
// showing. They apply to every platform the same way; only the learning check is Meta and
// TikTok's, because Google reports its own, and frequency needs a source that reports reach.
func (s *Service) resultFixes(ctx context.Context, tid uuid.UUID, row Row, days []Day, from time.Time, freq float64) []Fix {
	in := adhealth.Input{
		Platform:   platformName(row.Platform),
		Currency:   row.Currency,
		Active:     row.Status == StatusActive,
		Learns:     row.Platform == Meta || row.Platform == TikTok,
		Explained:  hasBlocking(row.Fixes),
		ResultsVia: resultsVia[row.Platform],
		Frequency:  freq,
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
