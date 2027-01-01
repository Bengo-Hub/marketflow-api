package worker

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/modules/adsmanager"
)

// The mail about an ad that stopped carries Meta's own words next to the explanation and the steps
// (owner, 2027-01-01), and the one after Facebook's hold says what to press and starts nothing.
func TestAdMailsSayWhatMetaSaid(t *testing.T) {
	db := openWorkerTestDB(t)
	tid := seedTenant(t, db, "adnotice")
	seedTenantAdmin(t, db, tid, "owner@example.com")
	notif, sent := captureNotifications(t)
	n := NewPublishFailureNotice(db, notif, "https://app.example", zap.NewNop())
	ctx := context.Background()
	held := time.Date(2026, 12, 30, 15, 11, 0, 0, time.UTC)
	f := adsmanager.FailedLaunch{TenantID: tid, CampaignID: uuid.New(), Name: "Arctic Sea", Reason: "r", At: held, CanRetry: true,
		Remedy: &adsmanager.Remedy{Title: "Facebook wants you to confirm it is you", Text: "It refuses new ads.", Steps: []string{"Press Start authentication.", "Wait."},
			Links: []adsmanager.RemedyLink{{Label: "Help", URL: "https://help.example"}, {Label: "Open it", URL: "https://ads.example", Step: 1}, {Label: "Connect", Page: "settings", Step: 2}},
			Said:  &adsmanager.Said{By: "Meta", Message: "Somebody may have tried to open your account.", Code: 31}}}
	n.Launch(ctx, f)
	n.Lifted(ctx, f)
	got := sent()
	if len(got) != 2 {
		t.Fatalf("%d mails", len(got))
	}
	text := func(i int) string {
		var all []string
		for _, part := range []string{"data", "metadata"} { // the subject travels in the metadata
			p, _ := got[i][part].(map[string]any)
			for _, v := range p {
				if s, ok := v.(string); ok {
					all = append(all, s)
				}
			}
		}
		return strings.Join(all, "\n")
	}
	for i, want := range [][]string{
		{"Your ad did not start", "Meta's own words: Somebody may have tried to open your account. (error 31)",
			"1. Press Start authentication.\n   Open it: https://ads.example\n2. Wait.\n\nHelp: https://help.example"},
		{"Facebook lets you make ads again", "\"Arctic Sea\" can start now", "press Try again", "by hand", "/campaigns/" + f.CampaignID.String()},
	} {
		for _, w := range want {
			if !strings.Contains(text(i), w) {
				t.Errorf("mail %d lacks %q:\n%s", i, w, text(i))
			}
		}
	}
}
