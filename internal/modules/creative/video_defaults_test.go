package creative

import (
	"context"
	"reflect"
	"testing"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent/serviceconfig"
)

// A new video ad starts from the business's market: a Kenyan business gets a Kenyan accent and
// honest tactics for its goal, never urgency by default.
func TestVideoDefaultsFor(t *testing.T) {
	db := openDB(t)
	ctx := context.Background()
	ke, xx := uuid.New(), uuid.New()
	for id, country := range map[uuid.UUID]string{ke: "KE", xx: "FR"} {
		db.Tenant.Create().SetID(id).SetName("Defaults " + id.String()).SetSlug("defaults-" + id.String()).SetCountry(country).SaveX(ctx)
		t.Cleanup(func() {
			_, _ = db.ServiceConfig.Delete().Where(serviceconfig.TenantID(id)).Exec(ctx)
			_ = db.Tenant.DeleteOneID(id).Exec(ctx)
		})
	}
	s := NewService(db, zap.NewNop())

	d := s.VideoDefaultsFor(ctx, ke, "leads")
	if d.VoiceAccent != "kenyan" || !reflect.DeepEqual(d.Tactics, []string{"educate_then_cta", "social_proof", "strong_cta"}) || d.Format == "" {
		t.Fatalf("Kenya, leads: %+v", d)
	}
	if d := s.VideoDefaultsFor(ctx, xx, "nonsense"); d.VoiceAccent != "" || !reflect.DeepEqual(d.Tactics, defaultTactics["sales"]) {
		t.Fatalf("unknown market and goal: %+v", d)
	}
	for _, tactics := range defaultTactics {
		for _, k := range tactics {
			if k == "urgency" || k == "loss_aversion" {
				t.Fatalf("%s is a default tactic", k)
			}
		}
	}
}

func TestTacticsForSetting(t *testing.T) {
	got := tacticsFor("sales", `{"sales":["demo"," ","story","curiosity","identity","contrast"]}`)
	if !reflect.DeepEqual(got, []string{"demo", "story", "curiosity", "identity"}) {
		t.Fatalf("setting: %v", got)
	}
	if got := tacticsFor("awareness", "not json"); !reflect.DeepEqual(got, defaultTactics["awareness"]) {
		t.Fatalf("bad setting: %v", got)
	}
}

// The autopilot and proposals get the same defaults as the Studio form, keeping what they chose.
func TestWithVideoDefaults(t *testing.T) {
	db := openDB(t)
	ctx := context.Background()
	tid := uuid.New()
	db.Tenant.Create().SetID(tid).SetName("WVD " + tid.String()).SetSlug("wvd-" + tid.String()).SetCountry("KE").SaveX(ctx)
	t.Cleanup(func() { _ = db.Tenant.DeleteOneID(tid).Exec(context.Background()) })
	s := NewService(db, zap.NewNop())
	b := newBrief(t, s, tid)

	in := s.WithVideoDefaults(ctx, tid, b.ID, VideoAdInput{Kind: "template"})
	if in.VoiceAccent != "kenyan" || len(in.Tactics) == 0 {
		t.Fatalf("defaults not applied: %+v", in)
	}
	kept := s.WithVideoDefaults(ctx, tid, b.ID, VideoAdInput{Voice: "v1", Tactics: []string{"story"}})
	if kept.VoiceAccent != "" || !reflect.DeepEqual(kept.Tactics, []string{"story"}) {
		t.Fatalf("choices not kept: %+v", kept)
	}
}
