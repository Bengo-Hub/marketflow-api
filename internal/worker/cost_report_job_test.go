package worker

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/bengobox/marketflow-api/internal/modules/admin"
)

// The monthly message gives the margin and lists only what is under the floor.
func TestCostReportMessageFlagsUnderTheFloor(t *testing.T) {
	var r admin.CostReport
	raw := `{"month":"2026-11","fx_kes_per_usd":129,"fx_source":"registry","margin_floor":0.3,
	 "totals":{"credits_charged":1200,"credits_kes":6000,"media_cost_usd":20,"media_cost_kes":2580,"margin":0.57},
	 "by_feature":[{"key":"video_ad","margin":0.12,"below_floor":true,"media_cost_kes":2000},{"key":"poster","margin":0.8,"media_cost_kes":100}],
	 "by_route":[{"key":"fal/hailuo-2.3-fast","below_floor":true,"media_cost_kes":500}],
	 "tenants":[{"name":"Shea Co","margin":0.9,"media_cost_kes":10}]}`
	if err := json.Unmarshal([]byte(raw), &r); err != nil {
		t.Fatal(err)
	}
	subject, text := costReportMessage(r)
	if subject != "MarketFlow cost report 2026-11: margin 57%" {
		t.Fatalf("subject = %q", subject)
	}
	for _, want := range []string{"video_ad: margin 12%", "fal/hailuo-2.3-fast: margin no revenue", "Features under the floor", "Routes under the floor"} {
		if !strings.Contains(text, want) {
			t.Fatalf("message lacks %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "poster") || strings.Contains(text, "Shea Co") || strings.Contains(text, "Businesses") {
		t.Fatalf("lines over the floor must not be listed:\n%s", text)
	}
}
