package rbac

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bengobox/marketflow-api/internal/rolesync"
)

// authSyncRequest is a verbatim copy of auth-api's syncServiceRolesRequest
// (internal/httpapi/handlers/rbac_handler.go). DisallowUnknownFields proves every field sent is one
// auth reads.
type authSyncRequest struct {
	Service  string `json:"service"`
	Complete bool   `json:"complete"`
	Roles    []struct {
		RoleCode    string   `json:"role_code"`
		Name        string   `json:"name"`
		Description string   `json:"description"`
		Scope       string   `json:"scope"`
		Permissions []string `json:"permissions"`
		Customer    bool     `json:"customer"`
	} `json:"roles"`
}

func decodeAuthSync(t *testing.T, body []byte) authSyncRequest {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	var req authSyncRequest
	if err := dec.Decode(&req); err != nil {
		t.Fatalf("auth would not decode the payload: %v\n%s", err, body)
	}
	return req
}

// MF #3: MarketFlow registers its own SSO roles (scope marketflow) so invites can grant them and
// the accounts site lists them. The push keeps the three roles, names and scope, now complete and
// with the permission codes of the MarketFlow role each maps to; the reviewer holds none.
func TestSSOCataloguePayload(t *testing.T) {
	body, err := rolesync.Payload(ServiceTag, SSOCatalogue())
	if err != nil {
		t.Fatal(err)
	}
	req := decodeAuthSync(t, body)
	if req.Service != "marketflow" || !req.Complete || len(req.Roles) != 3 {
		t.Fatalf("request = %+v", req)
	}
	byCode := map[string]int{}
	for i, r := range req.Roles {
		byCode[r.RoleCode] = i
		if r.Scope != "marketflow" || r.Customer || r.Name == "" || r.Description == "" {
			t.Errorf("role %+v", r)
		}
	}
	admin, member, reviewer := req.Roles[byCode["marketflow_admin"]], req.Roles[byCode["marketflow_member"]], req.Roles[byCode["marketflow_reviewer"]]
	if admin.Name != "MarketFlow admin" || member.Name != "MarketFlow member" || reviewer.Name != "MarketFlow app reviewer" {
		t.Fatalf("names %q %q %q", admin.Name, member.Name, reviewer.Name)
	}
	if len(admin.Permissions) == 0 || len(member.Permissions) == 0 || len(member.Permissions) >= len(admin.Permissions) {
		t.Errorf("admin %d, member %d permissions", len(admin.Permissions), len(member.Permissions))
	}
	for _, p := range member.Permissions {
		if !slices.Contains(admin.Permissions, p) || !RoleGrants(RoleMember, p) {
			t.Errorf("member holds %s", p)
		}
	}
	if len(reviewer.Permissions) != 0 {
		t.Errorf("reviewer permissions %v", reviewer.Permissions)
	}
}

// fakeAPIKey is a test fixture, not a credential.
const fakeAPIKey = "fixture-key" // secret-scan:allow

func catalogueSyncer(url string, attempts int) *rolesync.Syncer {
	return rolesync.New(rolesync.Config{AuthURL: url, APIKey: fakeAPIKey, Service: ServiceTag, MaxAttempts: attempts,
		BaseDelay: time.Millisecond, MaxDelay: 2 * time.Millisecond, CallTimeout: time.Second},
		func(context.Context) ([]rolesync.Role, error) { return SSOCatalogue(), nil })
}

// A failing auth is retried with the key and a decodable body each time, then the push succeeds.
func TestSSOCatalogueSyncRetries(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/s2s/roles/sync" || r.Method != http.MethodPost || r.Header.Get("X-API-Key") != fakeAPIKey {
			t.Errorf("bad request %s %s key=%q", r.Method, r.URL.Path, r.Header.Get("X-API-Key"))
		}
		var buf bytes.Buffer
		_, _ = buf.ReadFrom(r.Body)
		decodeAuthSync(t, buf.Bytes())
		if atomic.AddInt32(&calls, 1) < 3 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte(`{"synced":true,"count":3}`))
	}))
	defer srv.Close()
	if err := catalogueSyncer(srv.URL, 6).Sync(context.Background()); err != nil || calls != 3 {
		t.Fatalf("err=%v calls=%d", err, calls)
	}
}

// An auth that never recovers gets exactly the configured attempts, then an error; a 401 is not
// retried; no key means no push at all.
func TestSSOCatalogueSyncGivesUp(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()
	if err := catalogueSyncer(srv.URL, 4).Sync(context.Background()); err == nil || calls != 4 {
		t.Fatalf("err=%v calls=%d", err, calls)
	}

	var denied int32
	srv401 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt32(&denied, 1)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv401.Close()
	if err := catalogueSyncer(srv401.URL, 4).Sync(context.Background()); err == nil || denied != 1 {
		t.Fatalf("err=%v calls=%d", err, denied)
	}

	noKey := rolesync.New(rolesync.Config{AuthURL: srv401.URL, Service: ServiceTag},
		func(context.Context) ([]rolesync.Role, error) { return SSOCatalogue(), nil })
	if noKey.Enabled() || noKey.Sync(context.Background()) != nil || denied != 1 {
		t.Fatalf("a push went out without the internal key")
	}
}
