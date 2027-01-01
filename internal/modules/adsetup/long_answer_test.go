package adsetup

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/auditlog"
	"github.com/bengobox/marketflow-api/internal/platform/adtier"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
)

// slowFixture is a Meta ad account whose page waits one second for an answer.
func slowFixture(t *testing.T) (*Handler, *ent.ConnectedAccount) {
	t.Helper()
	h, _, a := setupFixture(t)
	if err := svcconfig.SetTenant(context.Background(), h.DB, a.TenantID, KeyAnswerWait, "1s", "test"); err != nil {
		t.Fatal(err)
	}
	return h, a
}

// The page is cut off after 60 seconds, so a button that takes longer answers in time and the work
// goes on by itself, also when the visitor has left the page.
func TestInTimeAnswersBeforeThePageIsCutOff(t *testing.T) {
	h, a := slowFixture(t)
	gone, leave := context.WithCancel(context.Background())
	r := httptest.NewRequest(http.MethodPost, "/x", nil).WithContext(gone)
	ended := make(chan error, 1)
	began := time.Now()
	_, finished, err := inTime(h, httptest.NewRecorder(), r, a, "slow", func(ctx context.Context) (int, error) {
		time.Sleep(2 * time.Second)
		ended <- ctx.Err()
		return 7, nil
	})
	if took := time.Since(began); finished || err != nil || took < time.Second || took > 1900*time.Millisecond {
		t.Fatalf("slow work: finished %v, error %v after %v", finished, err, took)
	}
	leave()
	select {
	case err := <-ended:
		if err != nil {
			t.Fatalf("the work was stopped with the page: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the work did not go on")
	}

	r = httptest.NewRequest(http.MethodPost, "/x", nil)
	n, finished, err := inTime(h, httptest.NewRecorder(), r, a, "quick", func(context.Context) (int, error) { return 7, errNotNow })
	if n != 7 || !finished || !errors.Is(err, errNotNow) {
		t.Fatalf("quick work: %d %v %v", n, finished, err)
	}
}

// Work that breaks ends in an error and frees the account; while it runs, a second press is refused.
func TestInTimeTakesOnePressAtATime(t *testing.T) {
	h, a := slowFixture(t)
	freed, held := 0, true
	h.Lock = func(context.Context, string, time.Duration) (func(), bool, error) {
		return func() { freed++ }, held, nil
	}
	r := httptest.NewRequest(http.MethodPost, "/x", nil)
	_, finished, err := inTime(h, httptest.NewRecorder(), r, a, "broken", func(context.Context) (int, error) { panic("broken") })
	if !finished || !errors.Is(err, errStopped) || freed != 1 {
		t.Fatalf("broken work: finished %v, error %v, freed %d", finished, err, freed)
	}
	held = false
	_, _, err = inTime(h, httptest.NewRecorder(), r, a, "second", func(context.Context) (int, error) {
		t.Error("a second press ran")
		return 0, nil
	})
	if !errors.Is(err, errBusy) {
		t.Fatalf("second press: %v", err)
	}
	h.Lock = func(context.Context, string, time.Duration) (func(), bool, error) {
		return nil, false, errors.New("no Redis")
	}
	if n, _, err := inTime(h, httptest.NewRecorder(), r, a, "no lock", func(context.Context) (int, error) { return 7, nil }); n != 7 || err != nil {
		t.Fatalf("without Redis the press still works: %d %v", n, err)
	}
}

// Approve that Meta refuses after the page was told to wait: the change says so, and can be decided
// again.
func TestALateRefusalIsOnTheChange(t *testing.T) {
	h, a := slowFixture(t)
	ctx := context.Background()
	h.Auto = &AutoOptimiser{H: h, Logger: zap.NewNop()}
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(1500 * time.Millisecond)
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"message":"The ad set is archived","code":100}}`))
	}))
	t.Cleanup(slow.Close)
	h.Meta = h.Meta.WithBase(slow.URL, slow.Client())
	h.Auto.log(ctx, a, Change{Kind: KindMetaPlacements, Key: "meta_placements:s1", Title: "Added placements", Status: ChangeApplied,
		Undo: map[string]any{"adset_id": "s1", "before": map[string]any{"publisher_platforms": []string{"facebook"}}}})
	row := h.DB.AuditLog.Query().Where(auditlog.SubjectIDEQ(a.ID)).OnlyX(ctx)

	r := httptest.NewRequest(http.MethodPost, "/x", nil)
	r.Header.Set("X-Tenant-ID", a.TenantID.String())
	rc := chi.NewRouteContext()
	rc.URLParams.Add("id", row.ID.String())
	w := httptest.NewRecorder()
	h.act(w, r.WithContext(context.WithValue(r.Context(), chi.RouteCtxKey, rc)), "undo")
	if w.Code != http.StatusAccepted || !strings.Contains(w.Body.String(), `"working":true`) {
		t.Fatalf("slow undo: %d %s", w.Code, w.Body)
	}
	for end := time.Now().Add(20 * time.Second); ; time.Sleep(200 * time.Millisecond) {
		c := changeOf(h.DB.AuditLog.GetX(ctx, row.ID))
		if len(c.Points) > 0 {
			if !strings.Contains(c.Points[0], "undo on ") || !strings.Contains(c.Points[0], "did not work: ") || c.Status != ChangeApplied || !c.CanUndo {
				t.Fatalf("the change: %+v", c)
			}
			return
		}
		if time.Now().After(end) {
			t.Fatal("the refusal never reached the change")
		}
	}
}

// Try again on a slow account answers 202 with the change as it stood and "working": true, and the
// try still ends up on its record.
func TestTryAgainSaysItIsStillWorking(t *testing.T) {
	h, a := slowFixture(t)
	ctx := context.Background()
	h.Gate = gateWith(adtier.AutoOptimise)
	h.Auto = &AutoOptimiser{H: h, Logger: zap.NewNop()}
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(1200 * time.Millisecond)
		_, _ = w.Write([]byte(`{"data":[]}`))
	}))
	t.Cleanup(slow.Close)
	h.Meta = h.Meta.WithBase(slow.URL, slow.Client())
	h.Auto.log(ctx, a, Change{Kind: KindMetaPlacements, Key: "meta_placements:s1", Title: "Added placements", Status: ChangeFailed, Error: "no"})
	row := h.DB.AuditLog.Query().Where(auditlog.SubjectIDEQ(a.ID)).OnlyX(ctx)

	r := httptest.NewRequest(http.MethodPost, "/x", nil)
	r.Header.Set("X-Tenant-ID", a.TenantID.String())
	rc := chi.NewRouteContext()
	rc.URLParams.Add("id", row.ID.String())
	w := httptest.NewRecorder()
	h.OptimiseRetry(w, r.WithContext(context.WithValue(r.Context(), chi.RouteCtxKey, rc)))
	var c Change
	if err := json.Unmarshal(w.Body.Bytes(), &c); err != nil {
		t.Fatal(err)
	}
	if w.Code != http.StatusAccepted || !c.Working || c.ID != row.ID.String() || c.Status != ChangeFailed {
		t.Fatalf("slow try again: %d %s", w.Code, w.Body)
	}
	for end := time.Now().Add(30 * time.Second); ; time.Sleep(200 * time.Millisecond) {
		if len(changeOf(h.DB.AuditLog.GetX(ctx, row.ID)).Attempts) > 0 {
			return
		}
		if time.Now().After(end) {
			t.Fatal("the try never reached its record")
		}
	}
}
