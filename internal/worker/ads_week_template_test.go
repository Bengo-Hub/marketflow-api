package worker

import (
	"context"
	"strings"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/modules/adsetup"
	"github.com/bengobox/marketflow-api/internal/modules/creative"
)

// The Monday Google Ads notice carries mf_google_ads_week_v1_btn for numbers whose window is
// closed: the business, applied and waiting counts, the score, and the campaigns page as the
// button suffix. The approval codes stay in the in-window text only.
func TestAdsWeekNoticeCarriesItsTemplate(t *testing.T) {
	mr := miniredis.RunT(t)
	w := &WeeklyReport{rdb: redis.NewClient(&redis.Options{Addr: mr.Addr()}), appURL: "https://marketflow.codevertexafrica.com"}
	tn := &ent.Tenant{ID: uuid.New(), Name: "Jua Kali Salon", Slug: "jua-kali-salon"}
	a := adsetup.AdsWeek{
		Applied: []adsetup.Change{{ID: uuid.NewString(), Title: "Sitelinks added"}},
		Waiting: []adsetup.Change{{ID: uuid.NewString(), Title: "Raise budget"}, {ID: uuid.NewString(), Title: "Add keywords"}},
		Score:   &adsetup.Trend{Latest: 0.875},
	}
	n := w.adsWhatsApp(context.Background(), tn, a, "2026-W49")
	if n.Kind != creative.TemplateAdsWeek || n.URLSuffix != "jua-kali-salon/campaigns" {
		t.Fatalf("template: %+v", n)
	}
	if strings.Join(n.Params, "|") != "Jua Kali Salon|1|2|87.5%" {
		t.Fatalf("params: %q", n.Params)
	}
	for _, p := range n.Params {
		if strings.Contains(p, "YES") {
			t.Fatal("no approval code in a template parameter")
		}
	}
	if !strings.Contains(n.Text, "Reply YES G") || strings.Contains(n.Text, "http") {
		t.Fatalf("in-window text keeps the codes and no link: %q", n.Text)
	}
	if got := adsWeekParams("", adsetup.AdsWeek{}); got[0] != "your business" || got[3] != "not reported by Google this week" {
		t.Fatalf("fallbacks: %q", got)
	}
}
