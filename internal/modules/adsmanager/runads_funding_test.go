package adsmanager

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/bengobox/marketflow-api/internal/integrations/google"
	"github.com/bengobox/marketflow-api/internal/platform/runads"
)

// A Google account on monthly invoicing: the plan says what its account budget has left and when
// it ends, and warns when either is short of the plan. An account without one adds nothing.
func TestGoogleAccountBudgetNotes(t *testing.T) {
	answer := ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(answer))
	}))
	defer srv.Close()
	h := runAdsHandler(nil) // now: 2026-11-24
	gt := &googleTarget{customer: "1", ads: google.Ads{HTTP: srv.Client(), Base: srv.URL, Version: "v26", AccessToken: "t"}}
	plan := func() PlatformPlan {
		return PlatformPlan{Platform: runads.Google, Days: 7, AccountTotal: 7000, Account: &PlanAccount{Currency: "KES"}}
	}

	answer = `{"results":[{"accountBudget":{"status":"APPROVED","approvedSpendingLimitMicros":"5000000000","amountServedMicros":"1000000000","approvedEndDateTime":"2026-11-27 23:59:59"}}]}`
	pp := plan()
	h.googleAccountBudget(context.Background(), gt, &pp)
	if len(pp.Notes) != 2 || !strings.Contains(pp.Notes[0], "KES 4000 left until 2026-11-27, less than this plan's KES 7000") ||
		!strings.Contains(pp.Notes[1], "ends before this plan") {
		t.Fatalf("short: %q", pp.Notes)
	}

	answer = `{"results":[{"accountBudget":{"status":"APPROVED","approvedSpendingLimitMicros":"50000000000","amountServedMicros":"0","approvedEndTimeType":"FOREVER"}}]}`
	pp = plan()
	h.googleAccountBudget(context.Background(), gt, &pp)
	if len(pp.Notes) != 1 || !strings.Contains(pp.Notes[0], "has KES 50000 left.") {
		t.Fatalf("enough: %q", pp.Notes)
	}

	answer = `{"results":[]}`
	pp = plan()
	h.googleAccountBudget(context.Background(), gt, &pp)
	if len(pp.Notes) != 0 {
		t.Fatalf("card billing: %q", pp.Notes)
	}
}
