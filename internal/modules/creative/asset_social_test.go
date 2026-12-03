package creative

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/integrations/meta"
)

// plainKeys "decrypts" by dropping a "sealed:" prefix.
type plainKeys struct{}

func (plainKeys) Decrypt(_ context.Context, s string) (string, error) {
	tok, ok := strings.CutPrefix(s, "sealed:")
	if !ok {
		return "", errors.New("not sealed")
	}
	return tok, nil
}

// fakeGraph is a Graph server answering a Page's photos and an Instagram account's media.
func fakeGraph(t *testing.T, calls *int32) *meta.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(calls, 1)
		if r.Method != http.MethodGet {
			t.Errorf("method %s: only reads are allowed", r.Method)
		}
		switch {
		case strings.HasSuffix(r.URL.Path, "/page1/photos") && r.URL.Query().Get("access_token") == "page-token":
			_, _ = w.Write([]byte(`{"data":[{"name":"Fresh shea butter jars","images":[{"source":"https://fb.example/shea.jpg","width":900,"height":900}]},
				{"name":"Team lunch","images":[{"source":"https://fb.example/lunch.jpg","width":900,"height":900}]}]}`))
		case strings.HasSuffix(r.URL.Path, "/ig1/media") && r.URL.Query().Get("access_token") == "page-token":
			_, _ = w.Write([]byte(`{"data":[{"media_type":"IMAGE","media_url":"https://ig.example/street.jpg","caption":"Our street at night"}]}`))
		default:
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"unexpected call"}}`))
		}
	}))
	t.Cleanup(srv.Close)
	return meta.NewClient("").WithBase(srv.URL, srv.Client())
}

// Social pictures join the picker after the website, labelled by platform, ranked by their
// captions: a caption naming the offering fits and is ticked, others are offered unticked.
func TestSocialPicturesRankedByCaption(t *testing.T) {
	reads := pageReads{Social: []socialPic{
		{URL: "https://fb.example/lunch.jpg", Caption: "Team lunch", Platform: "facebook"},
		{URL: "https://ig.example/shea.jpg", Caption: "New shea butter jars are in", Platform: "instagram"},
	}}
	out := assembleFor(nil, reads, nil, defaultAssetRules, nil, "Shea butter 250g", "")
	if len(out.Candidates) != 2 {
		t.Fatalf("candidates %+v", out.Candidates)
	}
	first := out.Candidates[0]
	if first.URL != "https://ig.example/shea.jpg" || first.Source != AssetFromSocial || first.From != "Your Instagram" || !first.Fits || !first.Preselected {
		t.Fatalf("fitting social picture: %+v", first)
	}
	second := out.Candidates[1]
	if second.From != "Your Facebook" || second.Fits || second.Preselected {
		t.Fatalf("unfitting social picture: %+v", second)
	}
	for _, s := range out.NotGathered {
		if s == "facebook" || s == "instagram" {
			t.Fatalf("%s still listed as not gathered", s)
		}
	}
}

func TestSocialRulesFromConfig(t *testing.T) {
	r := assetRulesFrom(map[string]any{"social_max": float64(6), "social_cache_minutes": float64(30)})
	if r.Social != 6 || r.SocialFor.Minutes() != 30 {
		t.Fatalf("rules %+v", r)
	}
	if d := assetRulesFrom(nil); d.Social != 24 || d.SocialFor.Minutes() != 60 {
		t.Fatalf("defaults %+v", d)
	}
	if off := assetRulesFrom(map[string]any{"social_max": float64(0)}); off.Social != 0 {
		t.Fatalf("social_max 0 should turn social pictures off: %+v", off)
	}
}

func TestHasScopes(t *testing.T) {
	if !hasScopes(nil, instagramReadScopes) {
		t.Fatal("unrecorded scopes should be tried")
	}
	if hasScopes([]string{"pages_show_list"}, instagramReadScopes) {
		t.Fatal("an account without instagram_basic was read")
	}
	if !hasScopes([]string{"instagram_basic", "pages_read_engagement"}, instagramReadScopes) {
		t.Fatal("granted scope refused")
	}
}

// With the tenant's connected Page and Instagram account, both are read (with the stored token,
// read-only) and interleaved; an account missing the read scope and a revoked one are skipped, and
// a tenant with nothing connected costs no Graph call.
func TestReadSocialConnectedAccounts(t *testing.T) {
	db := openDB(t)
	ctx := context.Background()
	tid := uuid.New()
	db.Tenant.Create().SetID(tid).SetName("Social Co").SetSlug("social-" + tid.String()).ExecX(ctx)
	t.Cleanup(func() { _ = db.Tenant.DeleteOneID(tid).Exec(ctx) })
	var calls int32
	f := NewAssetFinder(db, nil, nil, nil, zap.NewNop()).WithSocial(fakeGraph(t, &calls), plainKeys{})
	rules := defaultAssetRules
	tenant := &ent.Tenant{ID: tid}

	if got := f.socialPictures(ctx, tenant, rules); got != nil || calls != 0 {
		t.Fatalf("not connected: %v, %d calls", got, calls)
	}

	add := func(kind, ext, status string, scopes []string, md map[string]any) {
		a := db.ConnectedAccount.Create().SetTenantID(tid).SetPlatform("meta").SetAccountType(kind).SetExternalID(ext).
			SetDisplayName(ext).SetStatus(status).SetTokenCiphertext("sealed:page-token").SetScopes(scopes).SetMetadata(md).SaveX(ctx)
		t.Cleanup(func() { _ = db.ConnectedAccount.DeleteOneID(a.ID).Exec(ctx) })
	}
	add("facebook_page", "page1", "active", []string{"pages_show_list", "pages_read_engagement"}, map[string]any{})
	add("facebook_page", "page-revoked", "revoked", []string{"pages_read_engagement"}, map[string]any{})
	add("instagram_business", "ig-noscope", "active", []string{"pages_show_list"}, map[string]any{"page_id": "page1"})
	add("instagram_business", "ig1", "active", []string{"instagram_basic", "pages_read_engagement"}, map[string]any{"page_id": "page1"})

	got := f.socialPictures(ctx, tenant, rules)
	var urls []string
	for _, p := range got {
		urls = append(urls, p.Platform+":"+p.URL)
	}
	want := "facebook:https://fb.example/shea.jpg instagram:https://ig.example/street.jpg facebook:https://fb.example/lunch.jpg"
	if strings.Join(urls, " ") != want {
		t.Fatalf("got %v", urls)
	}

	rules.Social = 2
	if got := f.readSocial(ctx, tenant, rules); len(got.Pictures) != 2 || got.Failed {
		t.Fatalf("cap not kept: %+v", got)
	}
}
