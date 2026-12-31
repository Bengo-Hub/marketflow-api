package worker

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/encryption"
	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/providersetting"
	"github.com/bengobox/marketflow-api/internal/integrations/google"
	"github.com/bengobox/marketflow-api/internal/notifications"
)

// A tenant whose Google grant was revoked gets its Calendar marked expired and one notice; a
// working calendar is renewed and left alone.
func TestConnectedTokenHealthGoogleCalendar(t *testing.T) {
	if os.Getenv("SKIP_POSTGRES_TESTS") != "" {
		t.Skip("SKIP_POSTGRES_TESTS set")
	}
	admin, err := sql.Open("pgx", testWorkerPostgresDSN)
	if err != nil {
		t.Skipf("local postgres unavailable: %v", err)
	}
	if err := admin.Ping(); err != nil {
		_ = admin.Close()
		t.Skipf("local postgres unreachable: %v", err)
	}
	t.Cleanup(func() { _ = admin.Close() }) // after the schema is dropped, which a defer would not wait for
	ctx := context.Background()
	// Its own schema: the check reads every tenant's Calendar rows, so other tests' rows stay out.
	schemaName := "gcal_" + strings.ReplaceAll(uuid.NewString()[:8], "-", "")
	if _, err := admin.ExecContext(ctx, "CREATE SCHEMA "+schemaName); err != nil {
		t.Fatalf("create schema: %v", err)
	}
	t.Cleanup(func() { _, _ = admin.ExecContext(context.Background(), "DROP SCHEMA "+schemaName+" CASCADE") })
	sqlDB, err := sql.Open("pgx", testWorkerPostgresDSN+"&search_path="+schemaName)
	if err != nil {
		t.Fatal(err)
	}
	defer sqlDB.Close()
	db := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.Postgres, sqlDB)))
	defer db.Close()
	if err := db.Schema.Create(ctx); err != nil {
		t.Fatalf("schema create: %v", err)
	}

	key, err := encryption.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	keys := encryption.NewKeyProvider(nil, key)

	dead, live := uuid.New(), uuid.New()
	rows := map[uuid.UUID]uuid.UUID{}
	for tid, refresh := range map[uuid.UUID]string{dead: "RT-DEAD", live: "RT-GOOD"} {
		if _, err := db.Tenant.Create().SetID(tid).SetName("Cal " + refresh).SetSlug("cal-" + tid.String()).Save(ctx); err != nil {
			t.Fatal(err)
		}
		sealed, encrypted := keys.SealSecret(ctx, "refresh_token", refresh, true)
		row, err := db.ProviderSetting.Create().SetTenantID(tid.String()).SetProviderType(calendarProvider).SetProviderName(calendarName).
			SetEnvironment("production").SetKey("refresh_token").SetValue(sealed).SetIsSecret(true).SetIsEncrypted(encrypted).
			SetIsActive(true).SetStatus("active").Save(ctx)
		if err != nil {
			t.Fatal(err)
		}
		rows[tid] = row.ID
	}
	role, _ := db.MarketflowRole.Create().SetTenantID(dead).SetRoleCode("marketflow_admin").SetName("Admin").Save(ctx)
	u, err := db.MarketflowUser.Create().SetTenantID(dead).SetAuthServiceUserID(uuid.New()).SetEmail("owner@example.com").Save(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.UserRoleAssignment.Create().SetTenantID(dead).SetUserID(u.ID).SetRoleID(role.ID).SetAssignedBy(u.ID).Save(ctx); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	renewed := 0
	tokens := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		mu.Lock()
		renewed++
		mu.Unlock()
		if r.PostForm.Get("refresh_token") == "RT-DEAD" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = fmt.Fprint(w, `{"error":"invalid_grant","error_description":"Token has been expired or revoked."}`)
			return
		}
		_, _ = fmt.Fprint(w, `{"access_token":"AT","expires_in":3599,"token_type":"Bearer"}`) // secret-scan:allow
	}))
	defer tokens.Close()
	var sent []map[string]any
	notif := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var m map[string]any
		_ = json.NewDecoder(r.Body).Decode(&m)
		mu.Lock()
		sent = append(sent, m)
		mu.Unlock()
		w.WriteHeader(http.StatusAccepted)
		_, _ = fmt.Fprint(w, `{"status":"queued"}`)
	}))
	defer notif.Close()

	j := NewConnectedTokenHealth(db, keys, notifications.New(notifications.Config{BaseURL: notif.URL, APIKey: "test"}), "https://portal.example.com/", zap.NewNop())
	j.appToken = func(context.Context) (string, bool) { return "", false }
	j.youtube, j.tiktok = nil, nil
	j.calendar.OAuth = google.OAuth{TokenURL: tokens.URL}
	j.calendar.Client = func(context.Context) (google.Client, error) {
		return google.Client{ID: "id", Secret: "s", RedirectURL: "https://api.example.test/cb"}, nil // secret-scan:allow
	}

	checked, notified, err := j.check(ctx, time.Now().UTC())
	if err != nil || checked != 2 || notified != 1 {
		t.Fatalf("check: %d checked, %d notified, %v", checked, notified, err)
	}
	status := func(tid uuid.UUID) string {
		row, err := db.ProviderSetting.Get(ctx, rows[tid])
		if err != nil {
			t.Fatal(err)
		}
		return row.Status
	}
	if status(dead) != calendarExpired || status(live) != "active" {
		t.Errorf("statuses: dead %q, live %q", status(dead), status(live))
	}
	mu.Lock()
	if len(sent) != 1 || !strings.Contains(dataBody(sent[0]), "Google Calendar (meeting bookings) has stopped working") {
		t.Errorf("one notice naming the calendar: %+v", sent)
	}
	mu.Unlock()

	// The next day only the working calendar is renewed, and nobody is told again.
	if checked, notified, err := j.check(ctx, time.Now().UTC()); err != nil || checked != 1 || notified != 0 {
		t.Fatalf("second check: %d checked, %d notified, %v", checked, notified, err)
	}

	// Connecting again rewrites the row as active, so it is checked again.
	if _, err := db.ProviderSetting.Update().Where(providersetting.IDEQ(rows[dead])).SetStatus("active").Save(ctx); err != nil {
		t.Fatal(err)
	}
	if checked, _, err := j.check(ctx, time.Now().UTC()); err != nil || checked != 2 {
		t.Fatalf("after a reconnect: %d checked, %v", checked, err)
	}
	// No platform Calendar client: nothing to check, no error.
	j.calendar.Client = func(context.Context) (google.Client, error) { return google.Client{}, fmt.Errorf("not configured") }
	if checked, _, err := j.check(ctx, time.Now().UTC()); err != nil || checked != 0 {
		t.Fatalf("no client: %d checked, %v", checked, err)
	}
}
