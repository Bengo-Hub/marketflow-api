package integrations

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	authclient "github.com/Bengo-Hub/shared-auth-client"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/encryption"
	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/integrations/tiktok"
)

// A state carries the connections still to run, and only the stored record holds them.
func TestStateCarriesTheChain(t *testing.T) {
	h, _ := stateHandler(false)
	req := httptest.NewRequest(http.MethodGet, "/x", nil)
	state, err := h.issueStateFor(httptest.NewRecorder(), req, "t1", "u1", []string{stepTikTokPosting, stepTikTokComments})
	if err != nil {
		t.Fatal(err)
	}
	tenant, user, chain, err := h.redeemStateChain(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/cb", nil), state)
	if err != nil || tenant != "t1" || user != "u1" || len(chain) != 2 || chain[0] != stepTikTokPosting {
		t.Fatalf("redeemed %q %q %v %v", tenant, user, chain, err)
	}
	if _, _, _, err := h.redeemStateChain(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/cb", nil), state); err == nil {
		t.Fatal("a state is single use")
	}
}

// TikTok in one go: ads first, then posting, then (when set up) comments; a connected step is
// skipped, a step the plan has no room for is skipped, and the run ends on the integrations page.
func TestTikTokConnectAllChain(t *testing.T) {
	if os.Getenv("SKIP_POSTGRES_TESTS") != "" {
		t.Skip("SKIP_POSTGRES_TESTS set")
	}
	admin, err := sql.Open("pgx", testPostgresDSN)
	if err != nil {
		t.Skipf("local postgres unavailable: %v", err)
	}
	if err := admin.Ping(); err != nil {
		_ = admin.Close()
		t.Skipf("local postgres unreachable: %v", err)
	}
	t.Cleanup(func() { _ = admin.Close() }) // after the schema is dropped, which a defer would not wait for
	ctx := context.Background()
	// Its own schema, so a developer database's platform TikTok rows are never touched.
	schemaName := "ttchain_" + uuid.NewString()[:8]
	if _, err := admin.ExecContext(ctx, "CREATE SCHEMA "+schemaName); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = admin.ExecContext(context.Background(), "DROP SCHEMA "+schemaName+" CASCADE") })
	sqlDB, err := sql.Open("pgx", testPostgresDSN+"&search_path="+schemaName)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	db := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.Postgres, sqlDB)))
	if err := db.Schema.Create(ctx); err != nil {
		t.Fatal(err)
	}
	tid := uuid.New()
	if _, err := db.Tenant.Create().SetID(tid).SetName("TT").SetSlug("tt-shop").Save(ctx); err != nil {
		t.Fatal(err)
	}
	platform := func(ptype, pname string, kv map[string]string) {
		for k, v := range kv {
			if err := db.ProviderSetting.Create().SetTenantID("platform").SetProviderType(ptype).SetProviderName(pname).
				SetEnvironment("production").SetKey(k).SetValue(v).SetIsActive(true).SetStatus("active").Exec(ctx); err != nil {
				t.Fatal(err)
			}
		}
	}
	platform("tiktok_ads", "ads", map[string]string{"app_id": "ads-app", "app_secret": "s", "redirect_url": "https://api.example.com/tiktok/callback"})
	platform(tiktok.ProviderType, "oauth", map[string]string{"client_key": "login-key", "client_secret": "s2", "redirect_url": "https://api.example.com/creator/callback"})
	key, err := encryption.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	stateKey := []byte("test-state-key-0123456789abcdef") // secret-scan:allow
	h := NewHandler(db, stateKey, encryption.NewKeyProvider(nil, key), zap.NewNop()).WithPortal("https://portal.example.com")
	h.states = &memStates{}
	full := map[string]bool{}
	h.WithStepRoom(func(_ context.Context, _ uuid.UUID, provider string) bool { return !full[provider] })

	signedIn := func() *http.Request {
		req := httptest.NewRequest(http.MethodGet, "/integrations/tiktok-all/authorize", nil)
		req.Header.Set("X-Tenant-ID", tid.String())
		return req.WithContext(authclient.ContextWithClaims(req.Context(), &authclient.Claims{TenantID: tid.String()}))
	}
	stateOf := func(t *testing.T, raw string) string {
		t.Helper()
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		return u.Query().Get("state")
	}
	connect := func(accType, ext string) {
		if err := db.ConnectedAccount.Create().SetTenantID(tid).SetPlatform("tiktok").SetAccountType(accType).SetExternalID(ext).
			SetDisplayName(ext).SetStatus("active").SetMetadata(map[string]any{}).Exec(ctx); err != nil {
			t.Fatal(err)
		}
	}

	// 1. Nothing connected: the run starts with the ads app's advertiser page.
	rec := httptest.NewRecorder()
	h.TikTokConnectAll(rec, signedIn())
	var out map[string]string
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if rec.Code != http.StatusOK || !strings.HasPrefix(out["url"], tiktokAuthURL+"?app_id=ads-app") {
		t.Fatalf("start: %d %s", rec.Code, rec.Body)
	}

	// 2. The ads step succeeds: its callback goes straight on to TikTok's posting consent page.
	_, user, chain, err := h.redeemStateChain(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/cb", nil), stateOf(t, out["url"]))
	if err != nil || len(chain) != 2 {
		t.Fatalf("ads state: %v %v", chain, err)
	}
	connect(AccountTikTokAdvertiser, "adv-1")
	rec = httptest.NewRecorder()
	h.continueTikTok(rec, httptest.NewRequest(http.MethodGet, "/cb", nil), tid.String(), user, chain, "tiktok=connected")
	next := rec.Header().Get("Location")
	if rec.Code != http.StatusFound || !strings.HasPrefix(next, tiktok.AuthorizeURL) || !strings.Contains(next, "client_key=login-key") {
		t.Fatalf("after ads: %d %s", rec.Code, next)
	}

	// 3. Posting succeeds; comments are not set up on the platform, so the run ends on the page.
	_, _, chain, err = h.redeemStateChain(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/cb", nil), stateOf(t, next))
	if err != nil || len(chain) != 1 || chain[0] != stepTikTokComments {
		t.Fatalf("posting state: %v %v", chain, err)
	}
	connect(AccountTikTokCreator, "open-1")
	rec = httptest.NewRecorder()
	h.continueTikTok(rec, httptest.NewRequest(http.MethodGet, "/cb", nil), tid.String(), user, chain, "tiktok_creator=connected")
	if loc := rec.Header().Get("Location"); loc != "https://portal.example.com/tt-shop/settings/integrations?tiktok_creator=connected" {
		t.Fatalf("end: %s", loc)
	}

	// 4. Everything that can be connected is: the button has nothing to start.
	rec = httptest.NewRecorder()
	h.TikTokConnectAll(rec, signedIn())
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if rec.Code != http.StatusOK || out["url"] != "" {
		t.Fatalf("all done: %d %s", rec.Code, rec.Body)
	}

	// 5. Posting disconnected and the plan full: the run cannot start, and says why.
	if _, err := db.ConnectedAccount.Update().SetStatus("revoked").Where().Save(ctx); err != nil {
		t.Fatal(err)
	}
	connect(AccountTikTokAdvertiser, "adv-2")
	full[stepTikTokPosting] = true
	rec = httptest.NewRecorder()
	h.TikTokConnectAll(rec, signedIn())
	if rec.Code != http.StatusPaymentRequired {
		t.Fatalf("plan full: %d %s", rec.Code, rec.Body)
	}
}
