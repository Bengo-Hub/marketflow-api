package creative

import (
	"context"
	"time"

	"github.com/Bengo-Hub/httpware/objectstore"
	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/creativeasset"
	"github.com/bengobox/marketflow-api/internal/modules/videoshare"
	"go.uber.org/zap"
)

// TypeCreativeDrafts mirrors the media type marketflow-ai registers for the files
// it stores (internal/media/store.go there); the store needs it to resolve and
// delete their keys from this service.
const TypeCreativeDrafts = "creative-drafts"

// TypeAudioDrafts mirrors marketflow-ai's voice-over type (video ads).
const TypeAudioDrafts = "audio-drafts"

func init() {
	objectstore.Register(objectstore.MediaType{
		Name:         TypeCreativeDrafts,
		Public:       true,
		MaxBytes:     15 << 20,
		Allowed:      []string{"image/jpeg", "image/png"},
		CacheControl: "public, max-age=300",
	})
	objectstore.Register(objectstore.MediaType{
		Name:         TypeAudioDrafts,
		Public:       true,
		MaxBytes:     32 << 20,
		Allowed:      []string{"audio/mpeg"},
		CacheControl: "public, max-age=300",
	})
}

// purgeBatch bounds one pass; the partial index keeps each read small.
const purgeBatch = 200

// Purger deletes the files of drafts whose time is up and marks them purged.
type Purger struct {
	db     *ent.Client
	store  *objectstore.Store
	logger *zap.Logger
	nowFn  func() time.Time
	// sweepFaces ends expired brand face consents and repeats their purge (brandimages SweepFaces).
	sweepFaces func(ctx context.Context) (int, error)
	// afterUse re-checks posted videos each hour (posted_expiry.go); nil turns that off.
	afterUse *AfterUse
	// sweepShares ends video shares whose time is up (videoshare.Service.Sweep), before the
	// after-use sweep and the purge, so a file is kept exactly as long as a share needs it.
	sweepShares func(ctx context.Context) (int, error)
}

// WithShareSweep runs the video share sweep with each purge.
func (p *Purger) WithShareSweep(sweep func(ctx context.Context) (int, error)) *Purger {
	p.sweepShares = sweep
	return p
}

// WithFaceSweep runs the brand face sweep with each purge.
func (p *Purger) WithFaceSweep(sweep func(ctx context.Context) (int, error)) *Purger {
	p.sweepFaces = sweep
	return p
}

// NewPurger builds a Purger. A nil or unconfigured store turns it off.
func NewPurger(db *ent.Client, store *objectstore.Store, logger *zap.Logger) *Purger {
	return &Purger{db: db, store: store, logger: logger.Named("creative.purge"), nowFn: time.Now}
}

// Run purges hourly until ctx ends.
func (p *Purger) Run(ctx context.Context) {
	if !p.store.Enabled() {
		p.logger.Warn("creative draft purge off: object storage is not configured")
		return
	}
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if p.sweepFaces != nil {
				if n, err := p.sweepFaces(ctx); err != nil {
					p.logger.Warn("brand face sweep incomplete", zap.Error(err))
				} else if n > 0 {
					p.logger.Info("brand face consents ended", zap.Int("faces", n))
				}
			}
			if p.sweepShares != nil {
				if n, err := p.sweepShares(ctx); err != nil {
					p.logger.Warn("video share sweep incomplete", zap.Error(err))
				} else if n > 0 {
					p.logger.Info("video shares ended or expired", zap.Int("shares", n))
				}
			}
			// Posted videos that were still in use when their posts finished are checked again
			// (posted_expiry.go), so their files go once the ads that used them end.
			if _, err := p.SweepPosted(ctx); err != nil {
				p.logger.Warn("posted media sweep incomplete", zap.Error(err))
			}
			if n, err := p.Purge(ctx); err != nil {
				p.logger.Warn("creative draft purge failed", zap.Error(err))
			} else if n > 0 {
				p.logger.Info("creative drafts purged", zap.Int("files", n))
			}
			// Discarded drafts nobody acted on go for good once their files are gone.
			if n, err := p.PurgeDiscarded(ctx, DiscardPurgeAfter); err != nil {
				p.logger.Warn("discarded draft purge failed", zap.Error(err))
			} else if n > 0 {
				p.logger.Info("discarded drafts deleted", zap.Int("versions", n))
			}
		}
	}
}

// Purge deletes expired files, a batch at a time, and reports how many went.
// Replicas may overlap: deleting a missing file is not an error and the
// purged_at update is conditional.
func (p *Purger) Purge(ctx context.Context) (int, error) {
	total := 0
	for {
		rows, err := p.db.CreativeAsset.Query().
			Where(creativeasset.PurgedAtIsNil(), creativeasset.ExpiresAtLT(p.nowFn())).
			Order(ent.Asc(creativeasset.FieldExpiresAt)).
			Limit(purgeBatch).
			All(ctx)
		if err != nil || len(rows) == 0 {
			return total, err
		}
		done := 0
		for _, a := range rows {
			// A file a live video share still needs is kept: its countdown is cleared, and the
			// after-use sweep starts it again once the share ends.
			if videoshare.Shared(ctx, p.db, a.VersionID) {
				_ = p.db.CreativeAsset.Update().Where(creativeasset.ID(a.ID), creativeasset.PurgedAtIsNil()).ClearExpiresAt().Exec(ctx)
				continue
			}
			if err := p.store.Delete(ctx, a.StorageKey); err != nil {
				p.logger.Warn("draft file not deleted", zap.String("asset_id", a.ID.String()), zap.Error(err))
				continue
			}
			n, err := p.db.CreativeAsset.Update().
				Where(creativeasset.ID(a.ID), creativeasset.PurgedAtIsNil()).
				SetPurgedAt(p.nowFn()).
				Save(ctx)
			if err != nil {
				return total, err
			}
			done += n
		}
		total += done
		// A batch of only shared files is not progress: stop and let the next hour look again.
		if done == 0 || len(rows) < purgeBatch {
			return total, nil
		}
	}
}
