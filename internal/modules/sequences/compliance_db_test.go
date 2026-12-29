package sequences

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/nurturesequence"
	"github.com/bengobox/marketflow-api/internal/platform/compliance"
)

// messageReader blocks a message that says "cure" and counts what it read.
type messageReader struct{ calls int }

func (f *messageReader) Review(_ context.Context, _ uuid.UUID, lines []compliance.Line, _, _ string) (compliance.Verdict, error) {
	f.calls++
	for _, l := range lines {
		if strings.Contains(l.Text, "cure") {
			return compliance.Verdict{Status: compliance.StatusBlocked, Full: true, Findings: []compliance.Finding{{Line: l.Key, Blocks: true, Reason: "It promises a cure."}}}, nil
		}
	}
	return compliance.Verdict{Status: compliance.StatusPass, Full: true}, nil
}

func (f *messageReader) MediaWords(context.Context, uuid.UUID, string, bool) (compliance.Words, error) {
	return compliance.Words{}, nil
}

// A sequence is read when it is, or becomes, one that sends; switching it off or saving the same
// words reads nothing.
func TestSequenceIsReadWhenItSends(t *testing.T) {
	if os.Getenv("SKIP_POSTGRES_TESTS") != "" {
		t.Skip("SKIP_POSTGRES_TESTS set")
	}
	sqlDB, err := sql.Open("pgx", "postgres://postgres:postgres@localhost:5432/marketflow?sslmode=disable")
	if err != nil || sqlDB.Ping() != nil {
		t.Skip("local postgres unreachable")
	}
	db := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.Postgres, sqlDB)))
	t.Cleanup(func() { _ = db.Close() })
	ctx := context.Background()
	tid := uuid.New()
	db.Tenant.Create().SetID(tid).SetName("SC " + tid.String()).SetSlug("sc-" + tid.String()).ExecX(ctx)
	t.Cleanup(func() {
		_, _ = db.NurtureSequence.Delete().Where(nurturesequence.TenantID(tid)).Exec(ctx)
		_ = db.Tenant.DeleteOneID(tid).Exec(ctx)
	})
	r := &messageReader{}
	h := NewHandler(NewService(db, zap.NewNop()), zap.NewNop())
	h.Compliance = &compliance.Gate{AI: r, Logger: zap.NewNop()}
	router := chi.NewRouter()
	router.Post("/sequences", h.Create)
	router.Put("/sequences/{id}", h.Update)
	call := func(method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("X-Tenant-ID", tid.String())
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		return w
	}
	const bad = `"steps":[{"delay_hours":1,"channel":"sms","body":"The cure is here"}]`

	if w := call(http.MethodPost, "/sequences", `{"name":"Hi","trigger_event":"lead.created",`+bad+`}`); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "message 1 body") {
		t.Fatalf("a new one sends at once: %d %s", w.Code, w.Body)
	}
	w := call(http.MethodPost, "/sequences", `{"name":"Hi","trigger_event":"lead.created","active":false,`+bad+`}`)
	var made struct{ ID string }
	if err := json.Unmarshal(w.Body.Bytes(), &made); err != nil || w.Code != http.StatusCreated {
		t.Fatalf("one that is off: %d %s", w.Code, w.Body)
	}
	if r.calls != 1 {
		t.Fatalf("read %d times", r.calls)
	}
	path := "/sequences/" + made.ID
	if w := call(http.MethodPut, path, `{"active":true}`); w.Code != http.StatusConflict {
		t.Fatalf("switched on: %d %s", w.Code, w.Body)
	}
	if w := call(http.MethodPut, path, `{"active":true,"steps":[{"delay_hours":1,"channel":"sms","body":"Karibu"}]}`); w.Code != http.StatusOK {
		t.Fatalf("fixed: %d %s", w.Code, w.Body)
	}
	calls := r.calls
	for _, body := range []string{`{"name":"Hello"}`, `{"steps":[{"delay_hours":5,"channel":"sms","body":"Karibu"}]}`, `{"active":false,` + bad + `}`} {
		if w := call(http.MethodPut, path, body); w.Code != http.StatusOK || r.calls != calls {
			t.Fatalf("%s: %d %s, read %d more", body, w.Code, w.Body, r.calls-calls)
		}
	}
}
