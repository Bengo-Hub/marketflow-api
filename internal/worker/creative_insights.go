package worker

import (
	"context"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/integrations/meta"
	"github.com/bengobox/marketflow-api/internal/modules/adsmanager"
	"github.com/bengobox/marketflow-api/internal/modules/learning"
)

// creativeInsights stores a live boost's per-ad lifetime results on the Studio versions its ads
// came from (Phase 4 learning loop): 3 s view rate, hold, CTR and cost per result in
// metadata.insights. A version shown by two ads of the boost gets their sum. Best effort: a write
// that fails is tried again on the next tick, which reads Meta's lifetime totals anew.
func (a *AdInsights) creativeInsights(ctx context.Context, c *ent.Campaign, rows []meta.Insights) {
	if len(rows) == 0 {
		return
	}
	byVersion := groupByVersion(adsmanager.AdVersions(ctx, a.db, c), rows)
	now := time.Now()
	paused := alreadyPausedByOptimiser(c)
	for vid, ads := range byVersion {
		in := learning.Sum(ads, now)
		// The entry is written whole each tick, so the optimiser's verdict is carried from its log.
		in.Paused = allPaused(ads, paused)
		if err := learning.SaveCreativeInsights(ctx, a.db, c.TenantID, vid, c.ID, in); err != nil {
			a.logger.Warn("creative insights not saved", zap.String("campaign", c.ID.String()), zap.String("version_id", vid.String()), zap.Error(err))
		}
	}
}

// allPaused reports whether the optimiser paused every ad of a creative.
func allPaused(ads []learning.AdNumbers, paused map[string]bool) bool {
	for _, a := range ads {
		if !paused[a.AdID] {
			return false
		}
	}
	return len(ads) > 0
}

// groupByVersion turns Meta's per-ad rows into each version's ad numbers; ads of no known version
// are left out.
func groupByVersion(versions map[string]uuid.UUID, rows []meta.Insights) map[uuid.UUID][]learning.AdNumbers {
	out := map[uuid.UUID][]learning.AdNumbers{}
	for _, r := range rows {
		vid, ok := versions[r.AdID]
		if !ok || r.AdID == "" {
			continue
		}
		leads, conv := r.Results()
		out[vid] = append(out[vid], learning.AdNumbers{AdID: r.AdID, Impressions: parseInt64(r.Impressions), Clicks: parseInt64(r.Clicks),
			Views3s: r.ThreeSecondViews(), ThruPlays: r.ThruPlayCount(), Res: leads + conv, Spend: parseFloat(r.Spend), Currency: r.Currency})
	}
	return out
}
