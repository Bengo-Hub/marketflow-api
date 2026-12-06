package worker

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent/creativebrief"
	"github.com/bengobox/marketflow-api/internal/ent/creativeversion"
	"github.com/bengobox/marketflow-api/internal/modules/learning"
)

// The per-creative results merge into version metadata without losing other keys or other
// campaigns, the optimiser's pause is kept, and the winners come out best first.
func TestCreativeInsightsSaveAndOwnWinners(t *testing.T) {
	db := openWorkerTestDB(t)
	ctx := context.Background()
	tid := uuid.New()
	t.Cleanup(func() {
		ids, _ := db.CreativeBrief.Query().Where(creativebrief.TenantID(tid)).IDs(ctx)
		_, _ = db.CreativeVersion.Delete().Where(creativeversion.BriefIDIn(ids...)).Exec(ctx)
		_, _ = db.CreativeBrief.Delete().Where(creativebrief.TenantID(tid)).Exec(ctx)
	})
	brief := db.CreativeBrief.Create().SetTenantID(tid).SetTitle("Till").SaveX(ctx)
	mk := func(n int, hook string) uuid.UUID {
		return db.CreativeVersion.Create().SetTenantID(tid).SetBriefID(brief.ID).SetVersionNo(n).SetFormat("1080x1920").
			SetCopy(map[string]any{"script": map[string]any{"hooks": []any{hook}}}).
			SetMetadata(map[string]any{"stage": "render"}).SaveX(ctx).ID
	}
	a, b := mk(1, "Why did the till stop?"), mk(2, "Meet the new till")
	c1, c2 := uuid.New(), uuid.New()
	now := time.Now()
	if err := learning.SaveCreativeInsights(ctx, db, tid, a, c1, learning.Sum([]learning.AdNumbers{{AdID: "x", Impressions: 3000, Clicks: 60, Views3s: 900, ThruPlays: 180, Res: 6, Spend: 240, Currency: "KES"}}, now)); err != nil {
		t.Fatal(err)
	}
	if err := learning.SaveCreativeInsights(ctx, db, tid, a, c2, learning.Sum([]learning.AdNumbers{{AdID: "y", Impressions: 100, Spend: 5, Currency: "KES"}}, now)); err != nil {
		t.Fatal(err)
	}
	if err := learning.SaveCreativeInsights(ctx, db, tid, b, c1, learning.Sum([]learning.AdNumbers{{AdID: "z", Impressions: 3000, Res: 6, Spend: 120, Currency: "KES"}}, now)); err != nil {
		t.Fatal(err)
	}
	// Hook B lost the A/B: paused by the optimiser.
	if err := learning.MarkPaused(ctx, db, tid, b, c1); err != nil {
		t.Fatal(err)
	}
	va := db.CreativeVersion.GetX(ctx, a)
	if va.Metadata["stage"] != "render" || len(learning.VersionInsights(va.Metadata)) != 2 {
		t.Fatalf("merge kept the other keys and campaigns: %v", va.Metadata)
	}
	vb := db.CreativeVersion.GetX(ctx, b)
	if in := learning.VersionInsights(vb.Metadata)[c1.String()]; !in.Paused || in.Impressions != 3000 {
		t.Fatalf("the pause keeps the numbers: %+v", in)
	}
	lines, err := learning.OwnWinners(ctx, db, tid, now.Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(lines) != 1 || !strings.Contains(lines[0], "Why did the till stop?") || !strings.Contains(lines[0], "3 s view rate 29") {
		t.Fatalf("winners %v; the paused hook B is never a winner", lines)
	}
}
