package worker

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/encryption"
	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/connectedaccount"
	"github.com/bengobox/marketflow-api/internal/ent/providersetting"
	"github.com/bengobox/marketflow-api/internal/integrations/meta"
	"github.com/bengobox/marketflow-api/internal/modules/adsetup"
	"github.com/bengobox/marketflow-api/internal/platform/adconversions"
)

// graphFake answers every Graph call and keeps its address and body.
type graphFake struct {
	query url.Values
	body  map[string]any
	fail  error
}

func (g *graphFake) RoundTrip(r *http.Request) (*http.Response, error) {
	if g.fail != nil {
		return nil, g.fail
	}
	g.query, g.body = r.URL.Query(), nil
	b, _ := io.ReadAll(r.Body)
	_ = json.Unmarshal(b, &g.body)
	return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"events_received":1}`)), Request: r}, nil
}

// An event sent with the connection's token carries our app's proof, one sent with the business's
// own token does not, and a phone typed without its country code still matches.
func TestMetaEventProofAndPhone(t *testing.T) {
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
	if _, err := db.Tenant.Create().SetID(tid).SetName("CAPI " + tid.String()).SetSlug("capi-" + tid.String()).SetCountry("UG").Save(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = db.ProviderSetting.Delete().Where(providersetting.TenantIDEQ(tid.String())).Exec(ctx)
		_, _ = db.ConnectedAccount.Delete().Where(connectedaccount.TenantID(tid)).Exec(ctx)
		_ = db.Tenant.DeleteOneID(tid).Exec(ctx)
	})
	key, err := encryption.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	keys := encryption.NewKeyProvider(nil, key)
	sealed, err := keys.Encrypt(ctx, "conn-token")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ConnectedAccount.Create().SetTenantID(tid).SetPlatform("meta").SetAccountType("meta_ad_account").
		SetExternalID("act_9").SetDisplayName("Ads").SetStatus("active").SetTokenCiphertext(sealed).
		SetMetadata(map[string]any{}).Save(ctx); err != nil {
		t.Fatal(err)
	}
	set := func(k, v string) {
		t.Helper()
		if _, err := db.ProviderSetting.Create().SetTenantID(tid.String()).SetProviderType("meta_ads").SetProviderName("capi").
			SetKey(k).SetValue(v).SetIsActive(true).Save(ctx); err != nil {
			t.Fatal(err)
		}
	}
	set("pixel_id", "px-1")
	set(adsetup.CAPIAccountKey, "act_9")

	graph := &graphFake{}
	h := &ConversionsHandler{db: db, keys: keys, logger: zap.NewNop(), http: &http.Client{Transport: graph},
		metaSecret: func(context.Context) string { return "app-secret" }}
	ev := &ConversionEvent{TenantID: tid.String(), EventName: adconversions.Booking, OccurredAt: "2026-12-28T17:00:00Z",
		ConversionID: "c-1", Phone: "0757 123 456"}
	h.completePhone(ctx, ev)
	if ev.Phone != "+256757123456" {
		t.Fatalf("phone %q", ev.Phone)
	}
	if err := h.dispatchMetaCAPI(ctx, ev); err != nil {
		t.Fatal(err)
	}
	if graph.query.Get("access_token") != "conn-token" || graph.query.Get("appsecret_proof") != meta.Proof("conn-token", "app-secret") {
		t.Fatalf("query %v", graph.query)
	}
	row := graph.body["data"].([]any)[0].(map[string]any)
	if ph := row["user_data"].(map[string]any)["ph"].([]any); ph[0] != sum("256757123456") {
		t.Fatalf("phone hash %v", ph)
	}

	// Nothing that names the token may reach the log.
	graph.fail = errors.New("connection reset")
	if err := h.dispatchMetaCAPI(ctx, ev); err == nil || strings.Contains(err.Error(), "conn-token") {
		t.Fatalf("a failed call: %v", err)
	}
	graph.fail = nil

	// The business's own token belongs to another app, so our proof would make Meta refuse it.
	set("access_token", "own-token")
	if err := h.dispatchMetaCAPI(ctx, ev); err != nil {
		t.Fatal(err)
	}
	if graph.query.Get("access_token") != "own-token" || graph.query.Has("appsecret_proof") {
		t.Fatalf("own token: %v", graph.query)
	}
}

// A phone that cannot be completed is left as it was typed.
func TestCompletePhoneKeepsWhatItCannotRead(t *testing.T) {
	h := &ConversionsHandler{logger: zap.NewNop()}
	for in, want := range map[string]string{"": "", "12": "12", "+254 712 345 678": "+254712345678", "0712345678": "+254712345678"} {
		ev := &ConversionEvent{TenantID: "not-a-uuid", Phone: in}
		h.completePhone(context.Background(), ev)
		if ev.Phone != want {
			t.Errorf("%q became %q, want %q", in, ev.Phone, want)
		}
	}
}
