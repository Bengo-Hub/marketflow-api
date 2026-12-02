package planroom

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/middleware"
)

func fixedLimit(n int, has, known bool) func(context.Context, string, string) (int, bool, bool) {
	return func(context.Context, string, string) (int, bool, bool) { return n, has, known }
}

func fixedCount(n int, err error) map[string]middleware.PlanCounter {
	c := func(context.Context, uuid.UUID) (int, error) { return n, err }
	return map[string]middleware.PlanCounter{MaxLeads: c, MaxContacts: c}
}

// Every unreadable or unlimited case is no limit; at or past it is over.
func TestStanding(t *testing.T) {
	ctx, tid := context.Background(), uuid.New()
	cases := []struct {
		name     string
		o        *Overage
		over     bool
		wantLeft int
	}{
		{"nil", nil, false, -1},
		{"unknown snapshot", &Overage{Limit: fixedLimit(5, true, false), Count: fixedCount(9, nil)}, false, -1},
		{"plan without key", &Overage{Limit: fixedLimit(5, false, true), Count: fixedCount(9, nil)}, false, -1},
		{"unlimited", &Overage{Limit: fixedLimit(-1, true, true), Count: fixedCount(9, nil)}, false, -1},
		{"count failed", &Overage{Limit: fixedLimit(5, true, true), Count: fixedCount(0, errors.New("db"))}, false, -1},
		{"under", &Overage{Limit: fixedLimit(5, true, true), Count: fixedCount(3, nil)}, false, 2},
		{"at", &Overage{Limit: fixedLimit(5, true, true), Count: fixedCount(5, nil)}, true, 0},
		{"past", &Overage{Limit: fixedLimit(5, true, true), Count: fixedCount(7, nil)}, true, 0},
	}
	for _, c := range cases {
		st := c.o.Standing(ctx, tid, MaxLeads)
		if st.Over() != c.over || st.Left() != c.wantLeft {
			t.Errorf("%s: over %v left %d", c.name, st.Over(), st.Left())
		}
	}
}

// Owner, 2026-12-02: in warn_public (the default) a lead entered by hand is refused at the limit
// and every other lead is kept, flagged; under the limit nothing is held.
func TestLeadLimitWarnPublic(t *testing.T) {
	ctx, tid := context.Background(), uuid.New()
	at := LeadLimit{O: &Overage{Limit: fixedLimit(50, true, true), Count: fixedCount(50, nil)}}
	if block, over, limit := at.NewLead(ctx, tid, true); !block || !over || limit != 50 {
		t.Fatalf("manual at the limit: block %v over %v limit %d", block, over, limit)
	}
	if block, over, _ := at.NewLead(ctx, tid, false); block || !over {
		t.Fatalf("public at the limit is kept flagged: block %v over %v", block, over)
	}
	under := LeadLimit{O: &Overage{Limit: fixedLimit(50, true, true), Count: fixedCount(49, nil)}}
	if block, over, _ := under.NewLead(ctx, tid, true); block || over {
		t.Fatalf("under the limit: block %v over %v", block, over)
	}
}


// The alert names the limit, says what was kept and how to get more room.
func TestAlertText(t *testing.T) {
	subject, body := AlertText(MaxLeads, 50, "kept")
	if !strings.Contains(subject, "50 leads this billing period") || !strings.Contains(body, "kept") ||
		!strings.Contains(body, "Settings, Billing") || !strings.Contains(body, "next billing period") {
		t.Fatalf("lead alert: %q %q", subject, body)
	}
	subject, body = AlertText(MaxContacts, 200, "")
	if !strings.Contains(subject, "200 contacts") || strings.Contains(body, "billing period begins") {
		t.Fatalf("contact alert: %q %q", subject, body)
	}
}

// Without a known period the alert is keyed by the calendar month; with one, by the period.
func TestPeriodTag(t *testing.T) {
	tid := uuid.New()
	now := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	o := &Overage{Now: func() time.Time { return now }}
	if got := o.periodTag(context.Background(), tid); got != "2026-12" {
		t.Fatalf("month tag: %s", got)
	}
	start := time.Date(2026, 11, 25, 17, 12, 0, 0, time.UTC)
	o.PeriodStart = func(context.Context, string) (time.Time, bool) { return start, true }
	if got := o.periodTag(context.Background(), tid); got != "2026-11-25T17" {
		t.Fatalf("period tag: %s", got)
	}
}
