package adcampaigns

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/platform/adhealth"
)

// Meta's and TikTok's own statuses read as plain fixes that open the campaign there.
func TestMetaAndTikTokStatusFixes(t *testing.T) {
	got := statusFixes(metaStatusFixes, "PENDING_BILLING_INFO", "https://adsmanager.example/c1", "Meta Ads Manager")
	if len(got) != 1 || got[0].Severity != sevBlocking || got[0].Link != "https://adsmanager.example/c1" || got[0].LinkLabel != "Open in Meta Ads Manager" {
		t.Fatalf("billing: %+v", got)
	}
	if statusFixes(metaStatusFixes, "ACTIVE", "u", "Meta Ads Manager") != nil {
		t.Fatal("a running campaign has nothing to fix")
	}
	if got := statusFixes(tiktokStatusFixes, "CAMPAIGN_STATUS_ADVERTISER_AUDIT", "u", "TikTok Ads Manager"); len(got) != 1 || got[0].Link != "" {
		t.Fatalf("a review in progress needs no link: %+v", got)
	}
	for _, table := range []map[string]Fix{metaStatusFixes, tiktokStatusFixes} {
		for code, f := range table {
			if f.Title == "" || f.Fix == "" || f.Severity == "" {
				t.Fatalf("%s has no plain words", code)
			}
		}
	}
}

func TestAddFixesKeepsOneOfEachBlockingFirst(t *testing.T) {
	r := Row{Fixes: []Fix{{Code: "A", Severity: sevInfo}}}
	addFixes(&r, []Fix{{Code: "A", Severity: sevBlocking}, {Code: "B", Severity: sevBlocking}, {Code: "B", Severity: sevInfo}})
	if len(r.Fixes) != 2 || r.Fixes[0].Code != "B" || r.Fixes[1].Code != "A" {
		t.Fatalf("fixes: %+v", r.Fixes)
	}
}

// A big Meta or TikTok budget step carries the learning note on its record; Google's does not.
func TestPointsWarnOfBigBudgetSteps(t *testing.T) {
	daily := 3000.0
	ch := BudgetChange{Daily: &daily}
	got := points(Budget{Platform: TikTok, Currency: "KES", Mode: "daily", Daily: 1000}, ch)
	joined := strings.Join(got, " | ")
	if !strings.Contains(joined, "by 200%") || !strings.Contains(joined, "TikTok may start learning") {
		t.Fatalf("TikTok tripling its budget: %v", got)
	}
	for _, p := range points(Budget{Platform: Google, Currency: "KES", Mode: "daily", Daily: 1000}, ch) {
		if strings.Contains(p, "learning") {
			t.Fatalf("Google has no learning note: %v", p)
		}
	}
}

// A TikTok campaign whose click rate halved and that never left learning.
func TestResultFixes(t *testing.T) {
	now := time.Date(2026, 12, 25, 9, 0, 0, 0, time.UTC)
	s := &Service{now: func() time.Time { return now }}
	from := now.AddDate(0, 0, -14)
	var days []Day
	for i := 0; i < 14; i++ {
		clicks := int64(20)
		if i >= 7 {
			clicks = 8
		}
		days = append(days, Day{Date: from.AddDate(0, 0, i).Format("2006-01-02"), Impressions: 1000, Clicks: clicks, Conversions: 1, Spend: 500})
	}
	row := Row{Platform: TikTok, Status: StatusActive, Currency: "KES", ManageURL: "https://ads.tiktok.example/c1"}
	got := s.resultFixes(context.Background(), uuid.New(), row, days, from)
	byCode := map[string]Fix{}
	for _, f := range got {
		byCode[f.Code] = f
	}
	fat, ok := byCode[adhealth.CodeFatigue]
	if !ok || fat.Link != row.ManageURL || fat.LinkLabel != "Open in TikTok" {
		t.Fatalf("fatigue with a link: %+v", got)
	}
	learn, ok := byCode[adhealth.CodeLearning]
	if !ok || !strings.Contains(learn.Fix, "KES 500") || learn.Link != "" {
		t.Fatalf("learning sized at KES 500 a result, no link: %+v", got)
	}
	// Google reports its own learning.
	row.Platform = Google
	for _, f := range s.resultFixes(context.Background(), uuid.New(), row, days, from) {
		if f.Code == adhealth.CodeLearning {
			t.Fatal("no learning fix for Google")
		}
	}
}
