package worker

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/encryption"
	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/connectedaccount"
	"github.com/bengobox/marketflow-api/internal/ent/serviceconfig"
	"github.com/bengobox/marketflow-api/internal/platform/adconversions"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
)

func sum(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

func TestTikTokWebEventHashes(t *testing.T) {
	ev := &ConversionEvent{EventName: adconversions.NewLead, OccurredAt: "2026-12-25T08:00:00Z", ConversionID: "c-1",
		Ttclid: "click", Email: " Jane@Example.com ", Phone: "+254 712 345 678", ClientUserID: "lead-1"}
	e := tiktokWebEvent(ev, "C9", "SubmitForm")
	if e.PixelCode != "C9" || e.Event != "SubmitForm" || e.EventID != "c-1" || e.Ttclid != "click" {
		t.Fatalf("event: %+v", e)
	}
	if e.Email != sum("jane@example.com") || e.Phone != sum("+254712345678") || e.ExternalID != sum("lead-1") {
		t.Fatalf("hashes: %+v", e)
	}
	if e.At.UTC().Format("15:04") != "08:00" {
		t.Fatalf("time: %v", e.At)
	}
	if hashE164("n/a") != "" {
		t.Fatal("a phone with no digits hashes as empty")
	}
}

// A lead from a TikTok ad reaches the ad account's pixel under the mapped event; a Meta lead and a
// switched off event send nothing.
func TestTikTokEventDispatch(t *testing.T) {
	if os.Getenv("SKIP_POSTGRES_TESTS") != "" {
		t.Skip("SKIP_POSTGRES_TESTS set")
	}
	sqlDB, err := sql.Open("pgx", testWorkerPostgresDSN)
	if err != nil {
		t.Skipf("local postgres unavailable: %v", err)
	}
	if err := sqlDB.Ping(); err != nil {
		_ = sqlDB.Close()
		t.Skipf("local postgres unreachable: %v", err)
	}
	defer sqlDB.Close()
	db := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.Postgres, sqlDB)))
	defer db.Close()
	ctx := context.Background()

	tid := uuid.New()
	if _, err := db.Tenant.Create().SetID(tid).SetName("TT " + tid.String()).SetSlug("tt-" + tid.String()).Save(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = db.ConnectedAccount.Delete().Where(connectedaccount.TenantID(tid)).Exec(ctx)
		_, _ = db.ServiceConfig.Delete().Where(serviceconfig.TenantID(tid)).Exec(ctx)
		_ = db.Tenant.DeleteOneID(tid).Exec(ctx)
	})
	key, err := encryption.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	keys := encryption.NewKeyProvider(nil, key)
	sealed, err := keys.Encrypt(ctx, "tt-token")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ConnectedAccount.Create().SetTenantID(tid).SetPlatform("tiktok").SetAccountType("tiktok_advertiser").
		SetExternalID("adv-7").SetDisplayName("Codevertex").SetStatus("active").SetTokenCiphertext(sealed).
		SetMetadata(map[string]any{}).Save(ctx); err != nil {
		t.Fatal(err)
	}

	var tracked []map[string]any
	var token string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token = r.Header.Get("Access-Token")
		switch r.URL.Path {
		case "/pixel/list/":
			if r.URL.Query().Get("advertiser_id") != "adv-7" {
				t.Errorf("pixels of %s", r.URL.Query().Get("advertiser_id"))
			}
			_, _ = io.WriteString(w, `{"code":0,"data":{"pixels":[{"pixel_id":"1","pixel_code":"CXYZ","activity_status":"ACTIVE"}]}}`)
		case "/pixel/track/":
			var m map[string]any
			b, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(b, &m)
			tracked = append(tracked, m)
			_, _ = io.WriteString(w, `{"code":0,"data":{}}`)
		default:
			t.Errorf("unexpected call %s", r.URL)
		}
	}))
	defer srv.Close()
	h := &ConversionsHandler{db: db, keys: keys, logger: zap.NewNop(), http: srv.Client(), tiktokBase: srv.URL}

	lead := &ConversionEvent{TenantID: tid.String(), EventName: adconversions.NewLead, OccurredAt: "2026-12-25T08:00:00Z",
		ConversionID: "c-1", Ttclid: "click-1", Email: "a@b.co"}
	if err := h.dispatchTikTokEvent(ctx, lead); err != nil {
		t.Fatal(err)
	}
	if len(tracked) != 1 || tracked[0]["pixel_code"] != "CXYZ" || tracked[0]["event"] != "SubmitForm" || token != "tt-token" {
		t.Fatalf("tracked %v with %q", tracked, token)
	}

	meta := &ConversionEvent{TenantID: tid.String(), EventName: adconversions.NewLead, Fbclid: "f", LeadSource: "meta_ad"}
	if err := h.dispatchTikTokEvent(ctx, meta); err != nil || len(tracked) != 1 {
		t.Fatalf("a Meta lead went to TikTok: %v %d", err, len(tracked))
	}

	if err := svcconfig.SetTenant(ctx, db, tid, adconversions.KeyTikTokEvents, `{"NewLead":""}`, "test"); err != nil {
		t.Fatal(err)
	}
	if err := h.dispatchTikTokEvent(ctx, lead); err != nil || len(tracked) != 1 {
		t.Fatalf("a switched off event was sent: %v %d", err, len(tracked))
	}
}
