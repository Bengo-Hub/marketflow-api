package adsetup

import (
	"context"
	"testing"

	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/encryption"
	"github.com/bengobox/marketflow-api/internal/ent/auditlog"
	"github.com/bengobox/marketflow-api/internal/integrations/meta"
	"github.com/bengobox/marketflow-api/internal/platform/adtier"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
)

func metaAdSetsFixture() []map[string]any {
	return []map[string]any{
		// Manual placements, a narrow age range and Advantage+ audience off: both fixes apply.
		{"id": "s1", "name": "Fees KE", "campaign_id": "c1", "effective_status": "ACTIVE", "campaign": map[string]any{"name": "Fees"},
			"targeting": map[string]any{"geo_locations": map[string]any{"countries": []any{"KE"}}, "age_min": 18, "age_max": 40, "targeting_optimization": "none",
				"publisher_platforms": []any{"facebook"}, "facebook_positions": []any{"feed"}}},
		// An age floor of 30 is a hard limit Advantage+ audience would loosen: left alone.
		{"id": "s2", "name": "Over 30", "campaign_id": "c2", "effective_status": "ACTIVE", "campaign": map[string]any{"name": "Loans"},
			"targeting": map[string]any{"geo_locations": map[string]any{"countries": []any{"KE"}}, "age_min": 30}},
		// A special ad category: never changed.
		{"id": "s3", "name": "Rentals", "campaign_id": "c3", "effective_status": "ACTIVE",
			"campaign":  map[string]any{"name": "Rentals", "special_ad_categories": []any{"HOUSING"}},
			"targeting": map[string]any{"geo_locations": map[string]any{"countries": []any{"KE"}}, "publisher_platforms": []any{"instagram"}}},
		// Ended, though Meta still calls it active: it refuses every change, so none is sent.
		{"id": "s9", "name": "Last year", "campaign_id": "c9", "effective_status": "ACTIVE", "end_time": "2025-09-17T23:59:59+0300",
			"campaign":  map[string]any{"name": "Last year"},
			"targeting": map[string]any{"geo_locations": map[string]any{"countries": []any{"KE"}}, "publisher_platforms": []any{"facebook"}}},
		// Already automatic with Advantage+ audience on: nothing to do.
		{"id": "s4", "name": "Done", "campaign_id": "c4", "effective_status": "ACTIVE", "campaign": map[string]any{"name": "Done"},
			"targeting": map[string]any{"geo_locations": map[string]any{"countries": []any{"KE"}}, "targeting_automation": map[string]any{"advantage_audience": 1}}},
	}
}

const metaAdSetRecs = `{"data":[{"recommendations":[
	{"recommendation_signature":"sig-p1","type":"AUTOMATIC_PLACEMENTS","object_ids":["s1"],"recommendation_content":{"body":"Use automatic placements."}},
	{"recommendation_signature":"sig-a2","type":"ADVANTAGE_PLUS_AUDIENCE","object_ids":["s2"],"recommendation_content":{"body":"Use Advantage+ audience."}},
	{"recommendation_signature":"sig-f","type":"FRAGMENTATION","object_ids":["c3","c4"],"recommendation_content":{"body":"Combine ad sets."}}]}]}`

// MarketFlow's own ad set fixes: automatic placements and Advantage+ audience are applied with Undo
// on the ad sets that qualify, Meta's matching recommendation for the same ad set is not listed
// twice, Undo puts back only the keys a fix changed, and a refusal is retried only on Try again.
func TestMetaAdSetFixesWithUndo(t *testing.T) {
	db := autoDB(t)
	ctx := context.Background()
	key, _ := encryption.GenerateKey()
	keys := encryption.NewKeyProvider(nil, key)
	a := metaAccount(t, db, ctx, keys)
	f := &fakeMetaGraph{recs: metaAdSetRecs, adSets: metaAdSetsFixture()}
	srv := f.server(t)
	h := &Handler{DB: db, Keys: keys, Logger: zap.NewNop(), Gate: gateWith(adtier.AutoOptimise), Meta: meta.NewClient("v27.0").WithBaseURL(srv.URL)}
	o := &AutoOptimiser{H: h, Logger: zap.NewNop()}
	h.Auto = o

	for i := 0; i < 2; i++ {
		if err := o.RunAccount(ctx, a); err != nil {
			t.Fatal(err)
		}
	}
	if f.query.Get("effective_status") != `["ACTIVE"]` {
		t.Fatalf("ad set list request %v", f.query)
	}
	// One write per fix, both on s1; a second run sends nothing more.
	if len(f.posts) != 2 || f.posts[0] != "s1" || f.posts[1] != "s1" {
		t.Fatalf("writes %v", f.posts)
	}
	tg := f.adSet("s1")["targeting"].(map[string]any)
	if meta.ManualPlacements(tg) || !meta.AdvantageAudienceOn(tg) || tg["age_max"] != nil || tg["targeting_optimization"] != nil || meta.AgeMin(tg) != 18 || tg["geo_locations"] == nil {
		t.Fatalf("s1 after the fixes %+v", tg)
	}
	got := metaChanges(t, db, ctx, a)
	place, aud := got[metaFixKey(KindMetaPlacements, "s1")], got[metaFixKey(KindMetaAudience, "s1")]
	if place.Status != ChangeApplied || !place.CanUndo || place.Spend || place.CampaignID != "c1" || place.Platform != "meta" {
		t.Fatalf("placements %+v", place)
	}
	if aud.Status != ChangeApplied || !aud.CanUndo {
		t.Fatalf("audience %+v", aud)
	}
	if _, dup := got["meta_rec:AUTOMATIC_PLACEMENTS:s1"]; dup {
		t.Fatal("Meta's recommendation for s1 is listed next to MarketFlow's own fix")
	}
	if r := got["meta_rec:ADVANTAGE_PLUS_AUDIENCE:s2"]; r.Status != ChangePending {
		t.Fatalf("s2's age floor is left to the owner: %+v", r)
	}
	// The two fixes, s2's audience and the fragmentation recommendations, and the a1 ranking.
	if len(got) != 5 {
		t.Fatalf("changes %d: %+v", len(got), got)
	}

	// Undo of the audience fix puts back the flag (off) and the age cap and keeps automatic placements.
	row := db.AuditLog.Query().Where(auditlog.SubjectIDEQ(a.ID), payloadIs("key", metaFixKey(KindMetaAudience, "s1"))).OnlyX(ctx)
	c, err := h.Decide(ctx, a.TenantID, row.ID, "undo", "owner@example.test")
	if err != nil || c.Status != ChangeUndone || c.CanUndo {
		t.Fatalf("undo audience %+v %v", c, err)
	}
	tg = f.adSet("s1")["targeting"].(map[string]any)
	if meta.AdvantageAudienceOn(tg) || tg["targeting_automation"] == nil || meta.AgeMin(tg) != 18 || tg["age_max"] == nil || meta.ManualPlacements(tg) {
		t.Fatalf("s1 after undo of the audience %+v", tg)
	}
	// Undo of placements brings the hand-picked placements back.
	row = db.AuditLog.Query().Where(auditlog.SubjectIDEQ(a.ID), payloadIs("key", metaFixKey(KindMetaPlacements, "s1"))).OnlyX(ctx)
	if c, err := h.Decide(ctx, a.TenantID, row.ID, "undo", ""); err != nil || c.Status != ChangeUndone {
		t.Fatalf("undo placements %+v %v", c, err)
	}
	tg = f.adSet("s1")["targeting"].(map[string]any)
	if !meta.ManualPlacements(tg) || tg["facebook_positions"] == nil {
		t.Fatalf("s1 after undo of placements %+v", tg)
	}
	// An undone fix is not made again, and a second undo is refused.
	before := len(f.posts)
	if err := o.RunAccount(ctx, a); err != nil {
		t.Fatal(err)
	}
	if len(f.posts) != before {
		t.Fatalf("an undone fix was made again: %v", f.posts)
	}
	if _, err := h.Decide(ctx, a.TenantID, row.ID, "undo", ""); err == nil {
		t.Fatal("undo twice")
	}

	// Meta no longer suggesting an item clears it: a manual step is resolved, a waiting Apply expires.
	f.recs = `{"data":[]}`
	if err := o.RunAccount(ctx, a); err != nil {
		t.Fatal(err)
	}
	got = metaChanges(t, db, ctx, a)
	if got["meta_rec:FRAGMENTATION:c3,c4"].Status != ChangeResolved || got["meta_rec:ADVANTAGE_PLUS_AUDIENCE:s2"].Status != ChangeExpired {
		t.Fatalf("stale items %+v", got)
	}
}

// A refused fix is kept as failed with Meta's reason and not sent again by the daily run; Try again
// sends it once more. The business's Advantage+ audience switch off and the per-run cap hold.
func TestMetaAdSetFixRefusedRetryAndLimits(t *testing.T) {
	db := autoDB(t)
	ctx := context.Background()
	key, _ := encryption.GenerateKey()
	keys := encryption.NewKeyProvider(nil, key)
	a := metaAccount(t, db, ctx, keys)
	if err := svcconfig.SetTenant(ctx, db, a.TenantID, KeyMetaAudience, "off", "test"); err != nil {
		t.Fatal(err)
	}
	sets := metaAdSetsFixture()
	sets = append(sets, map[string]any{"id": "s5", "name": "Second", "campaign_id": "c5", "effective_status": "ACTIVE",
		"campaign": map[string]any{"name": "Second"}, "targeting": map[string]any{"geo_locations": map[string]any{"countries": []any{"UG"}}, "publisher_platforms": []any{"facebook"}}})
	f := &fakeMetaGraph{recs: `{"data":[]}`, adSets: sets, refuseAS: true}
	srv := f.server(t)
	h := &Handler{DB: db, Keys: keys, Logger: zap.NewNop(), Gate: gateWith(adtier.AutoOptimise), Meta: meta.NewClient("v27.0").WithBaseURL(srv.URL)}
	o := &AutoOptimiser{H: h, Logger: zap.NewNop()}
	h.Auto = o
	if err := svcconfig.SetPlatform(ctx, db, KeyMetaAdSetFixes, "1", "test"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = svcconfig.SetPlatform(ctx, db, KeyMetaAdSetFixes, "10", "test") })

	if err := o.RunAccount(ctx, a); err != nil {
		t.Fatal(err)
	}
	got := metaChanges(t, db, ctx, a)
	delete(got, "meta_rank:a1:quality,conversion") // the fake's ranking, not an ad set fix
	fail := got[metaFixKey(KindMetaPlacements, "s1")]
	if len(got) != 1 || fail.Status != ChangeFailed || fail.Error == "" {
		t.Fatalf("one refused write under the cap of 1, the audience switch off: %+v", got)
	}
	// The daily run leaves a fresh refusal alone and moves on to the next ad set.
	f.refuseAS = false
	if err := o.RunAccount(ctx, a); err != nil {
		t.Fatal(err)
	}
	if len(f.posts) != 1 || f.posts[0] != "s5" {
		t.Fatalf("writes %v: %+v", f.posts, metaChanges(t, db, ctx, a))
	}
	if got := metaChanges(t, db, ctx, a); got[metaFixKey(KindMetaPlacements, "s1")].Status != ChangeFailed {
		t.Fatal("a refused fix was sent again by the daily run")
	}
	// Try again sends it.
	row := db.AuditLog.Query().Where(auditlog.SubjectIDEQ(a.ID), payloadIs("key", metaFixKey(KindMetaPlacements, "s1"))).OnlyX(ctx)
	c, err := o.RetryOne(ctx, a, row)
	if err != nil || c.Status != ChangeApplied || len(c.Attempts) == 0 {
		t.Fatalf("try again %+v %v", c, err)
	}
	if _, ok := metaChanges(t, db, ctx, a)[metaFixKey(KindMetaAudience, "s1")]; ok {
		t.Fatal("Advantage+ audience applied with the business's switch off")
	}
}
