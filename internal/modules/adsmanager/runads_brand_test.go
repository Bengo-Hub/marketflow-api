package adsmanager

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/jpeg"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	entsql "entgo.io/ent/dialect/sql"
	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/campaign"
	"github.com/bengobox/marketflow-api/internal/integrations/google"
	"github.com/bengobox/marketflow-api/internal/platform/googlefirst"
	"github.com/bengobox/marketflow-api/internal/platform/runads"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
)

// googleFirstOn switches Google-first mode on for the tenant only.
func googleFirstOn(t *testing.T, db *ent.Client, tid uuid.UUID) {
	t.Helper()
	ctx := context.Background()
	if err := svcconfig.SetTenant(ctx, db, tid, googlefirst.Key, "on", "test"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = db.ServiceConfig.Delete().Where(func(s *entsql.Selector) { s.Where(entsql.EQ("tenant_id", tid)) }).Exec(ctx)
	})
}

// A plan without a video needs Google-first mode; with it the plan is Google only and its runs
// are recorded on the business, claimed once.
func TestRunAdsWithoutVideo(t *testing.T) {
	db := runAdsDB(t)
	tid, _ := runAdsFixture(t, db, map[string]any{"daily_budget": map[string]any{"meta": float64(1000), "google": float64(1000)}})
	h := runAdsHandler(db)
	ctx := context.Background()
	if _, _, err := h.BuildPlan(ctx, tid, uuid.Nil, Choice{}); !errors.Is(err, errNoVideo) {
		t.Fatalf("without Google-first mode: %v", err)
	}
	if code, name, _ := planError(errNoVideo); code != http.StatusBadRequest || name != "video_required" {
		t.Fatal("the refusal")
	}
	googleFirstOn(t, db, tid)
	on := true
	plan, pc, err := h.BuildPlan(ctx, tid, uuid.Nil, Choice{Platforms: []PlatformChoice{{Platform: "meta", Enabled: &on}}})
	if err != nil {
		t.Fatal(err)
	}
	if !pc.brand || plan.VersionID != "" {
		t.Fatalf("a run without a video: %+v", plan)
	}
	for _, pp := range plan.Platforms {
		if pp.Platform != runads.Google && (pp.Enabled || len(pp.Notes) == 0 || !strings.Contains(pp.Notes[0], "need a Studio video")) {
			t.Fatalf("%s must stay off with its reason: %+v", pp.Platform, pp)
		}
	}
	if ok, err := h.claimRun(ctx, tid, uuid.Nil, "fp", ""); err != nil || !ok {
		t.Fatalf("claim %v %v", ok, err)
	}
	if ok, _ := h.claimRun(ctx, tid, uuid.Nil, "fp", ""); ok {
		t.Fatal("claimed twice")
	}
	h.saveRun(ctx, tid, uuid.Nil, "fp", map[string]any{"status": runDone, "results": []PlatformResult{{Platform: "google", Status: "created"}}})
	if out, ok := h.storedRun(ctx, tid, uuid.Nil, "fp"); !ok || len(out.Results) != 1 {
		t.Fatal("the finished run replays from the business's record")
	}
	if db.Tenant.GetX(ctx, tid).Metadata[runads.TenantKey] == nil {
		t.Fatal("the record must not replace the rest of the metadata")
	}
}

// Texts come from the profile without ad copy, and the campaign row has no video.
func TestLaunchGoogleWithoutVideo(t *testing.T) {
	db := runAdsDB(t)
	tid, _ := runAdsFixture(t, db, nil)
	h := runAdsHandler(db)
	ctx := context.Background()
	tn := db.Tenant.GetX(ctx, tid)
	md := tn.Metadata
	md["tagline"] = "Handmade soap from Nairobi"
	md["offerings"] = []any{map[string]any{"name": "Bath soap", "description": "Gentle soap for every day"}, map[string]any{"name": "Gift boxes"}}
	tn = db.Tenant.UpdateOneID(tid).SetMetadata(md).SaveX(ctx)
	var pic bytes.Buffer
	_ = jpeg.Encode(&pic, image.NewRGBA(image.Rect(0, 0, 1300, 800)), nil)
	var sent string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, ".jpg"):
			_, _ = w.Write(pic.Bytes())
		case strings.HasSuffix(r.URL.Path, "googleAds:search"):
			_, _ = w.Write([]byte(`{"results":[]}`))
		case strings.HasSuffix(r.URL.Path, "googleAds:mutate"):
			b := new(bytes.Buffer)
			_, _ = b.ReadFrom(r.Body)
			sent = b.String()
			_, _ = w.Write([]byte(`{"mutateOperationResponses":[{"campaignResult":{"resourceName":"customers/1/campaigns/8"}}]}`))
		}
	}))
	defer srv.Close()
	h.RunAds.Fetch = srv.Client()
	pc := &planCtx{tenant: tn, version: &ent.CreativeVersion{TenantID: tid, Copy: map[string]any{}, Metadata: map[string]any{}},
		settings: runads.Fallback(), cur: "KES", brand: true}
	pc.google = &googleTarget{acc: &ent.ConnectedAccount{ID: uuid.New()}, customer: "1", timeZone: "Africa/Nairobi",
		finalURL: "https://soap.test", logoURL: srv.URL + "/logo.jpg", pictures: []string{srv.URL + "/p.jpg"},
		ads: google.Ads{HTTP: srv.Client(), Base: srv.URL, Version: "v26", AccessToken: "t"}}
	pp := PlatformPlan{Platform: runads.Google, Enabled: true, Daily: 1000, Days: 7, Total: 7000, AccountDaily: 1000, AccountTotal: 7000}
	res := h.launchGoogle(ctx, tid, pc, pp, strings.Repeat("b", 32))
	if res.Status != "created" {
		t.Fatalf("launch: %+v", res)
	}
	for _, want := range []string{"Bath soap", "Gift boxes", "Gentle soap for every day", "Handmade soap from Nairobi"} {
		if !strings.Contains(sent, want) {
			t.Fatalf("the profile's texts go to Google, %q missing", want)
		}
	}
	if strings.Contains(sent, `"fieldType":"YOUTUBE_VIDEO"`) || strings.Contains(sent, "youtubeVideoId") {
		t.Fatal("no video of ours")
	}
	row := db.Campaign.Query().Where(campaign.TenantIDEQ(tid)).OnlyX(ctx)
	if row.CreativeVersionID != nil {
		t.Fatal("the row has no video")
	}
}
