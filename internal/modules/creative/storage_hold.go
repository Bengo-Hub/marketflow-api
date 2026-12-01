package creative

import (
	"context"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/creativeasset"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
)

// Free-tier guard (Sprint 15): when the live files in the bucket pass the hold level, new video
// work waits in the queue instead of adding more. Posters are small and keep going. The hourly
// draft purge and the bucket lifecycle bring the level down, and the queued videos then start on
// their own. The level is service_config media.render_hold_bytes (platform), default 8 GiB, the
// same as the storage alert.
const (
	RenderHoldKey          = "media.render_hold_bytes"
	defaultRenderHoldBytes = int64(8) << 30
	// storageCheckEvery bounds the sum over creative_asset: at most once every 5 minutes a pod.
	storageCheckEvery = 5 * time.Minute
)

// storageGauge remembers the last live-bytes reading of this pod.
type storageGauge struct {
	mu     sync.Mutex
	at     time.Time
	full   bool
	logged time.Time
}

// holdLevel is the configured hold level in bytes; 0 or less turns the hold off.
func (r *Renderer) holdLevel(ctx context.Context) int64 {
	v := strings.TrimSpace(svcconfig.Value(ctx, r.db, uuid.Nil, RenderHoldKey))
	if v == "" {
		return defaultRenderHoldBytes
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return defaultRenderHoldBytes
	}
	return n
}

// storageFull reports whether new video work should wait. A failed reading never holds work.
func (r *Renderer) storageFull(ctx context.Context) bool {
	g := &r.storage
	g.mu.Lock()
	defer g.mu.Unlock()
	now := r.nowFn()
	if !g.at.IsZero() && now.Sub(g.at) < storageCheckEvery {
		return g.full
	}
	g.at = now
	level := r.holdLevel(ctx)
	if level <= 0 {
		g.full = false
		return false
	}
	var rows []struct {
		Sum int64 `json:"sum"`
	}
	if err := r.db.CreativeAsset.Query().Where(creativeasset.PurgedAtIsNil()).
		Aggregate(ent.Sum(creativeasset.FieldBytes)).Scan(ctx, &rows); err != nil || len(rows) == 0 {
		g.full = false
		return false
	}
	g.full = rows[0].Sum > level
	if g.full && now.Sub(g.logged) > time.Hour {
		g.logged = now
		r.logger.Warn("media storage above the hold level; new videos wait in the queue",
			zap.Int64("live_bytes", rows[0].Sum), zap.Int64("hold_bytes", level))
	}
	return g.full
}
