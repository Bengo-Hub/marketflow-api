package meetings

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/scheduledmeeting"
)

// The meetings list searches the attendee's name or email and takes plain dates for its range,
// the whole of date_to's day included.
func TestListSearchAndDates(t *testing.T) {
	if os.Getenv("SKIP_POSTGRES_TESTS") != "" {
		t.Skip("SKIP_POSTGRES_TESTS set")
	}
	sqlDB, err := sql.Open("pgx", testMeetingsPostgresDSN)
	if err != nil || sqlDB.Ping() != nil {
		t.Skip("local postgres unreachable")
	}
	db := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.Postgres, sqlDB)))
	t.Cleanup(func() { _ = db.Close() })
	ctx := context.Background()
	tid := uuid.New()
	db.Tenant.Create().SetID(tid).SetName("MS " + tid.String()).SetSlug("ms-" + tid.String()).ExecX(ctx)
	t.Cleanup(func() {
		_, _ = db.ScheduledMeeting.Delete().Where(scheduledmeeting.TenantID(tid)).Exec(ctx)
		_ = db.Tenant.DeleteOneID(tid).Exec(ctx)
	})
	day := time.Date(2030, 3, 10, 0, 0, 0, 0, time.UTC)
	db.ScheduledMeeting.Create().SetTenantID(tid).SetAttendeeName("Jane Wanjiku").SetAttendeeEmail("jane@example.com").SetScheduledAt(day.Add(15 * time.Hour)).ExecX(ctx)
	db.ScheduledMeeting.Create().SetTenantID(tid).SetAttendeeName("Peter Otieno").SetAttendeeEmail("peter@example.com").SetScheduledAt(day.Add(48 * time.Hour)).ExecX(ctx)
	h := NewHandler(NewService(db, nil, zap.NewNop()), zap.NewNop())

	first := func(query string) string {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/meetings?"+query, nil)
		req.Header.Set("X-Tenant-ID", tid.String())
		rec := httptest.NewRecorder()
		h.List(rec, req)
		var body struct {
			Data []struct {
				AttendeeName string `json:"attendee_name"`
			} `json:"data"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || len(body.Data) == 0 {
			t.Fatalf("%s: decode %v, %d rows", query, err, len(body.Data))
		}
		return body.Data[0].AttendeeName
	}
	if got := first("order=asc"); got != "Jane Wanjiku" {
		t.Fatalf("order=asc first: %q, want the soonest (Jane)", got)
	}
	if got := first(""); got != "Peter Otieno" {
		t.Fatalf("default first: %q, want the latest (Peter)", got)
	}
	list := func(query string) int {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/meetings?"+query, nil)
		req.Header.Set("X-Tenant-ID", tid.String())
		rec := httptest.NewRecorder()
		h.List(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: status %d %s", query, rec.Code, rec.Body.String())
		}
		var body struct {
			Total int `json:"total"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("decode: %v", err)
		}
		return body.Total
	}
	if n := list("q=jane"); n != 1 {
		t.Fatalf("q=jane: %d, want 1", n)
	}
	if n := list("q=example.com"); n != 2 {
		t.Fatalf("q by email domain: %d, want 2", n)
	}
	if n := list("date_from=2030-03-10&date_to=2030-03-10"); n != 1 {
		t.Fatalf("one day range: %d, want the 15:00 meeting only", n)
	}
	if n := list("date_from=2030-03-11"); n != 1 {
		t.Fatalf("from the 11th: %d, want 1", n)
	}
}
