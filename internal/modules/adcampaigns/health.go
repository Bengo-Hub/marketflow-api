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

// adSetsReader is a source that reports a campaign's running ads per running ad set.
type adSetsReader interface {
	AdSets(ctx context.Context, acc *ent.ConnectedAccount, externalID string) ([]adhealth.AdSet, error)
}

// AdSets reads a Meta campaign's running ads per ad set.
func (s metaSource) AdSets(ctx context.Context, acc *ent.ConnectedAccount, externalID string) ([]adhealth.AdSet, error) {
	tok, err := s.token(ctx, acc)
	if err != nil {
		return nil, err
	}
	sets, err := s.client.CampaignAdsPerSet(ctx, tok, externalID)
	if err != nil {
		return nil, err
	}
	out := make([]adhealth.AdSet, 0, len(sets))
	for _, a := range sets {
		out = append(out, adhealth.AdSet{Ads: a.Ads, Mixed: a.Mixed})
	}
	return out, nil
}

// liveReads are what the health checks read from the platform beyond the daily results, only
// for a running campaign and only from a source that reports them. Each read is best effort,
// like Diagnose: a failure leaves its check out.
type liveReads struct {
	// Frequency is the views per person over the last 7 full days, 0 when not read.
	Frequency float64
	// AdSets are the running ad sets with their running ads, nil when not read.
	AdSets []adhealth.AdSet
}

func (s *Service) readLive(ctx context.Context, src Source, acc *ent.ConnectedAccount, row Row) liveReads {
	var lr liveReads
	if row.Status != StatusActive {
		return lr
	}
	if fr, ok := src.(frequencyReader); ok {
		yesterday := s.now().UTC().AddDate(0, 0, -1)
		if f, err := fr.Frequency(ctx, acc, row.ExternalID, yesterday.AddDate(0, 0, -6), yesterday); err == nil {
			lr.Frequency = f
		}
	}
	if ar, ok := src.(adSetsReader); ok {
		if sets, err := ar.AdSets(ctx, acc, row.ExternalID); err == nil {
			lr.AdSets = sets
		}
	}
	return lr
}

// resultFixes reads one campaign's daily results with the shared ad-health rules: fatigue,
// frequency, too few ads per ad set, learning that never ends, clicks without results and a
// campaign that stopped showing. They apply to every platform the same way; only the learning
// check is Meta and TikTok's, because Google reports its own, and frequency and the ad count
// need a source that reports them.
func (s *Service) resultFixes(ctx context.Context, tid uuid.UUID, row Row, days []Day, from time.Time, live liveReads) []Fix {
	in := adhealth.Input{
		Platform:   platformName(row.Platform),
		Currency:   row.Currency,
		Active:     row.Status == StatusActive,
		Learns:     row.Platform == Meta || row.Platform == TikTok,
		Explained:  hasBlocking(row.Fixes),
		ResultsVia: resultsVia[row.Platform],
		Frequency:  live.Frequency,
		AdSets:     live.AdSets,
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
		out = append(out, guide(fix))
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
