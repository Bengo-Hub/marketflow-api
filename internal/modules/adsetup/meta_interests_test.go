package adsetup

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/encryption"
	"github.com/bengobox/marketflow-api/internal/ent/auditlog"
	"github.com/bengobox/marketflow-api/internal/ent/campaign"
	"github.com/bengobox/marketflow-api/internal/ent/creativebrief"
	"github.com/bengobox/marketflow-api/internal/ent/creativeversion"
	"github.com/bengobox/marketflow-api/internal/integrations/meta"
	"github.com/bengobox/marketflow-api/internal/modules/adinterests"
	"github.com/bengobox/marketflow-api/internal/platform/adtier"
	"github.com/bengobox/marketflow-api/internal/platform/fieldsuggest"
)

// An ad MarketFlow launched in the last three days without interests gets the ones of its own
// offering, once and with Undo (owner, 2026-12-28: "i have launched the ad, ensure any optimisation
// being built are applied"). An older ad set, one whose owner wanted none, one that names its own
// audience and one made outside MarketFlow are left alone.
func TestMetaInterestsOnALaunchedAd(t *testing.T) {
	db := autoDB(t)
	ctx := context.Background()
	key, _ := encryption.GenerateKey()
	keys := encryption.NewKeyProvider(nil, key)
	a := metaAccount(t, db, ctx, keys)
	tid := a.TenantID

	set := func(id string) map[string]any {
		return map[string]any{"id": id, "name": id, "campaign_id": "c-" + id, "effective_status": "ACTIVE", "campaign": map[string]any{"name": id},
			"targeting": map[string]any{"geo_locations": map[string]any{"countries": []any{"KE"}}, "age_min": 18, "targeting_automation": map[string]any{"advantage_audience": 1}}}
	}
	named := set("named")
	named["targeting"].(map[string]any)["flexible_spec"] = []any{map[string]any{"interests": []any{map[string]any{"id": "9", "name": "Own"}}}}
	f := &fakeMetaGraph{recs: `{"data":[]}`, adSets: []map[string]any{set("fresh"), set("old"), set("none"), named, set("outside")}}
	srv := f.server(t)

	b := db.CreativeBrief.Create().SetTenantID(tid).SetTitle("Toothgel").SetOffering(map[string]any{"name": "Bright Toothgel"}).SaveX(ctx)
	v := db.CreativeVersion.Create().SetTenantID(tid).SetBriefID(b.ID).SetVersionNo(1).SetKind("video_ad").SetFormat("9:16").SetStatus("approved").SaveX(ctx)
	t.Cleanup(func() {
		_, _ = db.Campaign.Delete().Where(campaign.TenantIDEQ(tid)).Exec(ctx)
		_, _ = db.CreativeVersion.Delete().Where(creativeversion.TenantIDEQ(tid)).Exec(ctx)
		_, _ = db.CreativeBrief.Delete().Where(creativebrief.TenantIDEQ(tid)).Exec(ctx)
	})
	launched := func(adSet string, start time.Time, plan map[string]any) {
		db.Campaign.Create().SetTenantID(tid).SetName(adSet).SetPlatform("meta").SetStatus("active").SetMetaAdsetID(adSet).
			SetCreativeVersionID(v.ID).SetStartDate(start).SetMetadata(map[string]any{"launch": map[string]any{"plan": plan}}).ExecX(ctx)
	}
	now := time.Now()
	launched("fresh", now.Add(-time.Hour), map[string]any{"interests": nil})
	launched("old", now.AddDate(0, 0, -5), map[string]any{})
	launched("none", now.Add(-time.Hour), map[string]any{"interests": []any{}})
	launched("named", now.Add(-time.Hour), map[string]any{})

	ai := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"items": []string{"Oral hygiene", "Skin care"}})
	}))
	t.Cleanup(ai.Close)
	client := meta.NewClient("v27.0").WithBaseURL(srv.URL)
	h := &Handler{DB: db, Keys: keys, Logger: zap.NewNop(), Gate: gateWith(adtier.AutoOptimise), Meta: client,
		Interests: &adinterests.Finder{DB: db, Meta: client, Logger: zap.NewNop(),
			Writer: &fieldsuggest.Client{URL: ai.URL, Key: "k", HTTP: ai.Client(), Sleep: func(context.Context, time.Duration) {}}}}
	o := &AutoOptimiser{H: h, Logger: zap.NewNop()}
	h.Auto = o

	for i := 0; i < 2; i++ {
		if err := o.RunAccount(ctx, a); err != nil {
			t.Fatal(err)
		}
	}
	if len(f.posts) != 1 || f.posts[0] != "fresh" {
		t.Fatalf("writes %v", f.posts)
	}
	tg := f.adSet("fresh")["targeting"].(map[string]any)
	if !meta.HasDetailedTargeting(tg) || !meta.AdvantageAudienceOn(tg) || tg["geo_locations"] == nil || meta.AgeMin(tg) != 18 {
		t.Fatalf("targeting %+v", tg)
	}
	fix := metaFixKey(KindMetaInterests, "fresh")
	if c := metaChanges(t, db, ctx, a)[fix]; c.Status != ChangeApplied || !c.CanUndo || c.Spend {
		t.Fatalf("change %+v", c)
	}
	row := db.AuditLog.Query().Where(auditlog.SubjectIDEQ(a.ID), payloadIs("key", fix)).OnlyX(ctx)
	if c, err := h.Decide(ctx, tid, row.ID, "undo", "owner@example.test"); err != nil || c.Status != ChangeUndone {
		t.Fatalf("undo %+v %v", c, err)
	}
	if tg = f.adSet("fresh")["targeting"].(map[string]any); meta.HasDetailedTargeting(tg) || !meta.AdvantageAudienceOn(tg) {
		t.Fatalf("after undo %+v", tg)
	}
	writes := len(f.posts)
	if err := o.RunAccount(ctx, a); err != nil || len(f.posts) != writes {
		t.Fatalf("undone interests were added again: %v %v", err, f.posts)
	}
}

func TestWantsNoInterests(t *testing.T) {
	plan := func(p any) map[string]any { return map[string]any{"launch": map[string]any{"plan": p}} }
	for name, c := range map[string]struct {
		meta map[string]any
		want bool
	}{
		"nothing stored": {nil, false},
		"not chosen":     {plan(map[string]any{"interests": nil}), false},
		"none wanted":    {plan(map[string]any{"interests": []any{}}), true},
		"some chosen":    {plan(map[string]any{"interests": []any{map[string]any{"id": uuid.NewString()}}}), false},
	} {
		if got := wantsNoInterests(c.meta); got != c.want {
			t.Errorf("%s: %v", name, got)
		}
	}
}
