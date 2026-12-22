package integrations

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
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/encryption"
	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/providersetting"
)

// A Calendar whose grant Google refused shows as one expired account, so the card asks for a
// reconnect instead of saying "Connected".
func TestCalendarCardNeedsReconnect(t *testing.T) {
	if os.Getenv("SKIP_POSTGRES_TESTS") != "" {
		t.Skip("SKIP_POSTGRES_TESTS set")
	}
	sqlDB, err := sql.Open("pgx", testPostgresDSN)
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
	if _, err := db.Tenant.Create().SetID(tid).SetName("Cal card " + tid.String()).SetSlug("cal-card-" + tid.String()).Save(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = db.ProviderSetting.Delete().Where(providersetting.TenantIDEQ(tid.String())).Exec(ctx)
		_ = db.Tenant.DeleteOneID(tid).Exec(ctx)
	})
	key, err := encryption.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	keys := encryption.NewKeyProvider(nil, key)
	h := NewHandler(db, []byte("0123456789abcdef0123456789abcdef"), keys, zap.NewNop())
	if err := h.upsertTenantKV(ctx, tid.String(), providerGoogleCalendar, "oauth", map[string]string{
		"refresh_token": "RT1", "calendar_id": "primary",
	}, []string{"refresh_token"}); err != nil {
		t.Fatal(err)
	}

	card := func() map[string]any {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/integrations", nil)
		req.Header.Set("X-Tenant-ID", tid.String())
		h.ListTenant(rec, req)
		var out struct {
			Integrations []map[string]any `json:"integrations"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("%d %s", rec.Code, rec.Body.String())
		}
		for _, it := range out.Integrations {
			if it["provider"] == providerGoogleCalendar {
				return it
			}
		}
		t.Fatalf("no calendar card: %s", rec.Body.String())
		return nil
	}
	if c := card(); c["connected"] != true || c["accounts"] != nil {
		t.Fatalf("a working calendar has no reconnect account: %+v", c)
	}

	// The daily check marked the refresh token expired.
	if _, err := db.ProviderSetting.Update().Where(providersetting.TenantIDEQ(tid.String()),
		providersetting.ProviderTypeEQ(providerGoogleCalendar), providersetting.KeyEQ("refresh_token")).SetStatus("expired").Save(ctx); err != nil {
		t.Fatal(err)
	}
	c := card()
	accts, _ := c["accounts"].([]any)
	if len(accts) != 1 {
		t.Fatalf("one reconnect account: %+v", c)
	}
	a, _ := accts[0].(map[string]any)
	if a["health"] != "expired" || a["external_id"] != "primary" || !strings.Contains(a["problem"].(string), "Connect Google Calendar again") {
		t.Errorf("reconnect account: %+v", a)
	}

	// Connecting again writes the refresh token as active: the card is healthy again.
	if err := h.upsertTenantKV(ctx, tid.String(), providerGoogleCalendar, "oauth", map[string]string{
		"refresh_token": "RT2", "calendar_id": "primary",
	}, []string{"refresh_token"}); err != nil {
		t.Fatal(err)
	}
	if c := card(); c["accounts"] != nil {
		t.Errorf("reconnected calendar still asks: %+v", c)
	}
}
