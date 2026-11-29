package campaigns

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/platform/adbudget"
)

func TestRunDays(t *testing.T) {
	// Midnight Nairobi to 23:59:59 Nairobi a week later, as the form sends it in UTC.
	s := time.Date(2026, 11, 29, 21, 0, 0, 0, time.UTC)
	e := time.Date(2026, 12, 6, 20, 59, 59, 0, time.UTC)
	if d := runDays(&s, &e); d != 7 {
		t.Fatalf("days = %d", d)
	}
	if d := runDays(&s, nil); d != 0 {
		t.Fatalf("no end: %d", d)
	}
}

// A Google campaign at USD 5 a day for 7 days with a cap of 10 is refused with a 400 that names
// the cap it needs; a manual campaign is never checked.
func TestCreateRefusesABudgetThatDoesNotFit(t *testing.T) {
	h := NewHandler(nil, zap.NewNop()).WithBudgetCheck(func(ctx context.Context, _ uuid.UUID, in adbudget.Input) adbudget.Result {
		return adbudget.Check(ctx, in, adbudget.FallbackMinUSD, nil)
	})
	body := `{"name":"Soap","platform":"google","budget_daily":5,"budget_total":10,"currency":"USD",` +
		`"start_date":"2026-11-29T21:00:00Z","end_date":"2026-12-06T20:59:59Z"}`
	r := httptest.NewRequest(http.MethodPost, "/campaigns", bytes.NewBufferString(body))
	r.Header.Set("X-Tenant-ID", uuid.NewString())
	w := httptest.NewRecorder()
	h.Create(w, r)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "budget_does_not_fit") || !strings.Contains(w.Body.String(), "USD 70") {
		t.Fatalf("create = %d %s", w.Code, w.Body)
	}
	if _, ok := budgetInput(budgetFields{platform: "manual", daily: 1}); ok {
		t.Fatal("a manual campaign has no platform minimum")
	}
	if in, ok := budgetInput(budgetFields{platform: "tiktok", total: 140, start: ptr(time.Now()), end: ptr(time.Now().Add(7 * 24 * time.Hour))}); !ok || in.DailyBudget != 20 {
		t.Fatalf("a total over 7 days is 20 a day: %+v %v", in, ok)
	}
}

func ptr[T any](v T) *T { return &v }
