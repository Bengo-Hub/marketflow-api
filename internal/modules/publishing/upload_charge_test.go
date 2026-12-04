package publishing

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent/connectedaccount"
	"github.com/bengobox/marketflow-api/internal/ent/creativeasset"
	"github.com/bengobox/marketflow-api/internal/ent/publishjob"
	"github.com/bengobox/marketflow-api/internal/ent/serviceconfig"
)

func TestUploadPostRulesFrom(t *testing.T) {
	if r := uploadPostRulesFrom(nil); r != DefaultUploadPostRules {
		t.Fatalf("defaults %+v", r)
	}
	r := uploadPostRulesFrom(map[string]any{"credits_per_platform": 2.0, "included_feature": "x_feature"})
	if r.CreditsPerPlatform != 2 || r.IncludedFeature != "x_feature" {
		t.Fatalf("set %+v", r)
	}
	for _, bad := range []any{-1.0, 1.5, 101.0, "3"} {
		if r := uploadPostRulesFrom(map[string]any{"credits_per_platform": bad}); r.CreditsPerPlatform != 1 {
			t.Errorf("%v: %+v", bad, r)
		}
	}
}

// Option C (owner, 2026-12-05): the dedicated feature decides once the catalogue lists it; until
// then the fallback feature does; an unreadable catalogue keeps the dedicated one.
func TestUploadPlanFeatureFallsBackUntilCatalogued(t *testing.T) {
	r := DefaultUploadPostRules
	for _, c := range []struct {
		in, known bool
		want      string
	}{{true, true, r.IncludedFeature}, {false, true, r.FallbackFeature}, {false, false, r.IncludedFeature}} {
		u := &UploadCharge{InCatalog: func(context.Context, string) (bool, bool) { return c.in, c.known }}
		if got := u.planFeature(context.Background(), r); got != c.want {
			t.Errorf("in=%v known=%v: %s", c.in, c.known, got)
		}
	}
	off := uploadPostRulesFrom(map[string]any{"fallback_feature": ""})
	u := &UploadCharge{InCatalog: func(context.Context, string) (bool, bool) { return false, true }}
	if got := u.planFeature(context.Background(), off); got != r.IncludedFeature {
		t.Errorf("fallback off: %s", got)
	}
}

// chargeLog records the charges an UploadCharge makes.
type chargeLog struct {
	keys    []string
	units   []int64
	refuse  bool
	failErr error
}

func (c *chargeLog) charge(_ context.Context, _ uuid.UUID, units int64, key, _ string) (bool, error) {
	if c.failErr != nil {
		return false, c.failErr
	}
	if c.refuse {
		return false, nil
	}
	c.keys, c.units = append(c.keys, key), append(c.units, units)
	return true, nil
}

func schedule(h *Handler, tid uuid.UUID, body map[string]any) (int, map[string]any) {
	b, _ := json.Marshal(body)
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/api/v1/publishing/jobs", bytes.NewReader(b))
	r.Header.Set("X-Tenant-ID", tid.String())
	h.Schedule(w, r)
	var out map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return w.Code, out
}

// Posting an upload on a plan without it costs credits per platform, once per version and
// platform; a plan that includes it, and a made ad, cost nothing; short of credits, or a charge
// that cannot be made, posts nothing and says what to do.
func TestScheduleChargesUploadsPerPlatform(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	tenant, version := seedVideo(t, db)
	t.Cleanup(func() { _, _ = db.PublishJob.Delete().Where(publishjob.TenantIDEQ(tenant)).Exec(ctx) })
	db.CreativeVersion.UpdateOneID(version).SetStatus("approved").SetMetadata(map[string]any{"source": "upload"}).ExecX(ctx)
	asset := db.CreativeAsset.Query().Where(creativeasset.VersionIDEQ(version)).OnlyX(ctx)
	account := db.ConnectedAccount.Query().Where(connectedaccount.TenantIDEQ(tenant)).OnlyX(ctx)
	body := map[string]any{"asset_id": asset.ID.String(), "connected_account_ids": []string{account.ID.String()}}

	included, balance := false, 0
	log := &chargeLog{}
	h := &Handler{Store: &EntStore{DB: db}, Logger: zap.NewNop(), UploadCharge: &UploadCharge{DB: db,
		HasFeature: func(_ context.Context, _, feature string) bool { return included && feature == DefaultUploadPostRules.IncludedFeature },
		Balance:    func(context.Context, uuid.UUID) (int, bool) { return balance, true },
		Charge:     log.charge}}

	// Short of credits: 402 credits_exhausted with the numbers, nothing posted or charged.
	code, out := schedule(h, tenant, body)
	if code != http.StatusPaymentRequired || out["code"] != "credits_exhausted" || !strings.Contains(out["error"].(string), "Buy AI credits") {
		t.Fatalf("short: %d %v", code, out)
	}
	if d, _ := out["details"].(map[string]any); d["credits_needed"] != 1.0 || d["upgrade_path"] != "/settings/billing" {
		t.Fatalf("details %v", out["details"])
	}
	if n := db.PublishJob.Query().Where(publishjob.TenantIDEQ(tenant)).CountX(ctx); n != 0 || len(log.keys) != 0 {
		t.Fatalf("short posted %d, charged %v", n, log.keys)
	}

	// The charge service down: 503, nothing posted.
	balance, log.failErr = 5, errors.New("down")
	if code, out := schedule(h, tenant, body); code != http.StatusServiceUnavailable || out["code"] != "credits_unavailable" {
		t.Fatalf("down: %d %v", code, out)
	}
	// The charge refused (the balance moved): 402.
	log.failErr, log.refuse = nil, true
	if code, out := schedule(h, tenant, body); code != http.StatusPaymentRequired || out["code"] != "credits_exhausted" {
		t.Fatalf("refused: %d %v", code, out)
	}

	// Enough credits: one charge keyed by version and platform, then the post.
	log.refuse = false
	if code, out := schedule(h, tenant, body); code != http.StatusCreated {
		t.Fatalf("paid: %d %v", code, out)
	}
	if len(log.keys) != 1 || log.keys[0] != "upload_post:"+version.String()+":facebook" || log.units[0] != 1 {
		t.Fatalf("charges %v %v", log.keys, log.units)
	}
	// A repeat (a retried request) is never charged again.
	if code, _ := schedule(h, tenant, body); code != http.StatusCreated || len(log.keys) != 1 {
		t.Fatalf("repeat charged %v", log.keys)
	}

	// A plan that includes posting uploads, and a made ad, cost nothing.
	db.PublishJob.Delete().Where(publishjob.TenantIDEQ(tenant)).ExecX(ctx)
	included, balance = true, 0
	if code, _ := schedule(h, tenant, body); code != http.StatusCreated || len(log.keys) != 1 {
		t.Fatalf("included: %d %v", code, log.keys)
	}
	db.PublishJob.Delete().Where(publishjob.TenantIDEQ(tenant)).ExecX(ctx)
	included = false
	db.CreativeVersion.UpdateOneID(version).SetMetadata(map[string]any{}).ExecX(ctx)
	if code, _ := schedule(h, tenant, body); code != http.StatusCreated || len(log.keys) != 1 {
		t.Fatalf("made ad: %d %v", code, log.keys)
	}

	// The post plan carries the quote for an upload.
	db.PublishJob.Delete().Where(publishjob.TenantIDEQ(tenant)).ExecX(ctx)
	db.CreativeVersion.UpdateOneID(version).SetMetadata(map[string]any{"source": "upload"}).ExecX(ctx)
	p, err := h.BuildPostPlan(ctx, tenant, version, asset.CreatedAt)
	if err != nil || p.UploadPost == nil || p.UploadPost.Credits != 1 || p.UploadPost.Enough || !strings.Contains(PostPlanText(p), "Cost: 1 AI credit") {
		t.Fatalf("plan %+v %v", p.UploadPost, err)
	}
}

// The price is a per-tenant setting over the platform's, multiplied by the platforms; platforms
// already posted to are not charged again.
func TestUploadQuotePerPlatform(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	tenant := uuid.New()
	t.Cleanup(func() {
		_, _ = db.ServiceConfig.Delete().Where(serviceconfig.TenantID(tenant)).Exec(ctx)
		_, _ = db.PublishJob.Delete().Where(publishjob.TenantIDEQ(tenant)).Exec(ctx)
	})
	db.ServiceConfig.Create().SetTenantID(tenant).SetConfigKey(UploadPostKey).SetConfigValue(`{"credits_per_platform": 2}`).
		SetConfigType("json").ExecX(ctx)
	c := &UploadCharge{DB: db, Balance: func(context.Context, uuid.UUID) (int, bool) { return 3, true }}
	q := c.Quote(ctx, tenant, nil, []string{Facebook, Instagram, Facebook})
	if q.Included || q.CreditsPerPlatform != 2 || q.Credits != 4 || len(q.Platforms) != 2 || q.Enough || q.Balance != 3 {
		t.Fatalf("quote %+v", q)
	}
	asset := uuid.New()
	db.PublishJob.Create().SetTenantID(tenant).SetAssetID(asset).SetConnectedAccountID(uuid.New()).SetPlatform(Facebook).
		SetScheduledAt(time.Now()).SetDedupeKey(uuid.NewString()).ExecX(ctx)
	if q := c.Quote(ctx, tenant, &asset, []string{Facebook, Instagram}); q.Credits != 2 || len(q.Platforms) != 1 || !q.Enough {
		t.Fatalf("after a post %+v", q)
	}

	// The quote route without a version: the plan's price.
	h := &Handler{Store: &EntStore{DB: db}, Logger: zap.NewNop(), UploadCharge: c}
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "/api/v1/publishing/upload-quote?platforms=facebook,instagram", nil)
	r.Header.Set("X-Tenant-ID", tenant.String())
	h.UploadQuote(w, r)
	var got UploadPostQuote
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || w.Code != http.StatusOK || got.Credits != 4 {
		t.Fatalf("route %d %s", w.Code, w.Body.String())
	}
	w = httptest.NewRecorder()
	r = httptest.NewRequest(http.MethodGet, "/api/v1/publishing/upload-quote?platforms=myspace", nil)
	r.Header.Set("X-Tenant-ID", tenant.String())
	if h.UploadQuote(w, r); w.Code != http.StatusBadRequest {
		t.Fatalf("unknown platform %d", w.Code)
	}
}
