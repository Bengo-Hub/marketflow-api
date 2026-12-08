package worker

import (
	"context"
	"math/rand/v2"
	"time"

	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/integrations/meta"
	"github.com/bengobox/marketflow-api/internal/modules/adsmanager"
	"github.com/bengobox/marketflow-api/internal/modules/learning"
)

// dynamicAssets reads a live dynamic creative boost's results per ad text and per video (Meta's
// body_asset and video_asset breakdowns of the one ad), at most every DynamicReadEvery and two
// calls a read. The results go on the boost (launch.state.dynamic.results) and the winning hook
// onto the video's version as its proven hook, for the learning loop. Best effort: a failed read
// is tried again on a later tick.
func (a *AdInsights) dynamicAssets(ctx context.Context, c *ent.Campaign, token string, st adsmanager.State, now time.Time) {
	if st.Dynamic == nil || st.AdID == "" {
		return
	}
	if r := st.Dynamic.Results; r != nil && now.Sub(r.ReadAt) < adsmanager.DynamicReadEvery {
		return
	}
	read := func(breakdown string) ([]meta.AssetRow, error) {
		return withJitterRetry(ctx, 2, func() ([]meta.AssetRow, error) {
			return a.meta.AdAssetInsights(ctx, token, st.AdID, breakdown)
		})
	}
	bodies, err := read(meta.BreakdownBody)
	if err != nil {
		a.logger.Debug("dynamic asset insights skipped", zap.String("campaign", c.ID.String()), zap.Error(err))
		return
	}
	videos, err := read(meta.BreakdownVideo)
	if err != nil {
		// The hooks are still worth keeping; the videos are read again next time.
		a.logger.Debug("dynamic video insights skipped", zap.String("campaign", c.ID.String()), zap.Error(err))
	}
	res := adsmanager.PickDynamicResults(bodies, videos, *st.Dynamic, now)
	if err := adsmanager.SaveDynamicResults(ctx, a.db, c.ID, res); err != nil {
		a.logger.Warn("dynamic asset results not saved", zap.String("campaign", c.ID.String()), zap.Error(err))
		return
	}
	top := res.TopBody
	if top == nil || top.Hook == "" || c.CreativeVersionID == nil {
		return // the boost's own text won, or nothing has enough impressions yet
	}
	p := learning.ProvenHook{Hook: top.Hook, CampaignID: c.ID.String(), Impressions: top.Impressions, Clicks: top.Clicks,
		Results: top.Results, Spend: top.Spend, Currency: top.Currency, At: now.UTC()}
	if err := learning.SaveProvenHook(ctx, a.db, c.TenantID, *c.CreativeVersionID, p); err != nil {
		a.logger.Warn("proven hook not saved", zap.String("campaign", c.ID.String()), zap.Error(err))
	}
}

// withJitterRetry runs call up to attempts times, waiting half a second to a second and a half
// between tries, and stops when ctx ends.
func withJitterRetry[T any](ctx context.Context, attempts int, call func() (T, error)) (T, error) {
	var out T
	var err error
	for i := 0; i < attempts; i++ {
		if out, err = call(); err == nil {
			return out, nil
		}
		if i == attempts-1 {
			break
		}
		wait := 500*time.Millisecond + time.Duration(rand.Int64N(int64(time.Second)))
		select {
		case <-ctx.Done():
			return out, ctx.Err()
		case <-time.After(wait):
		}
	}
	return out, err
}
