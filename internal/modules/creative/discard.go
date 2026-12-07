package creative

import (
	"context"
	"fmt"
	"os"
	"time"

	entsql "entgo.io/ent/dialect/sql"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/campaign"
	"github.com/bengobox/marketflow-api/internal/ent/creativeasset"
	"github.com/bengobox/marketflow-api/internal/ent/creativebrief"
	"github.com/bengobox/marketflow-api/internal/ent/creativeversion"
	"github.com/bengobox/marketflow-api/internal/ent/publishjob"
	"github.com/bengobox/marketflow-api/internal/modules/audit"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
)

// Discarded drafts (owner, 2026-11-14): a WhatsApp Discard keeps the Studio draft for a while,
// in case the tap was a mistake, then hard deletes it (row and files) when nobody acted on it,
// so storage stays clean. Acting on it (an edit, a storyboard, a render, an approval) after the
// discard keeps it.

// OSTurnDiscarded is marketflow-ai reporting a WhatsApp Discard tap for a turn's video.
const OSTurnDiscarded = "discarded"

// metaDiscardedAt records when the owner discarded a draft; metaDiscardPurgeAt is when it may
// be hard deleted (the discard time plus the tenant's window, or now for a permanent delete).
const (
	metaDiscardedAt    = "discarded_at"
	metaDiscardPurgeAt = "discard_purge_at"
)

// DiscardWindowKey is the service-config key (owner 2026-11-19: configurable) for how long a
// discarded draft is kept before the hard delete: a Go duration ("24h") or a number of hours.
// A tenant row overrides the platform row, which overrides MF_CREATIVE_DISCARD_PURGE_AFTER.
const DiscardWindowKey = "creative.discard_purge_after"

// Bounds for the configured window: never less than an hour (a mistaken tap can be undone),
// never more than 30 days.
const (
	minDiscardWindow = time.Hour
	maxDiscardWindow = 30 * 24 * time.Hour
)

// DiscardWindow is the tenant's window before a discarded draft is hard deleted (shared
// tenant-over-platform reader: platform/svcconfig).
func (s *Service) DiscardWindow(ctx context.Context, tenantID uuid.UUID) time.Duration {
	return svcconfig.Duration(ctx, s.db, tenantID, DiscardWindowKey, DiscardPurgeAfter, minDiscardWindow, maxDiscardWindow)
}

// DiscardPurgeAfter is how long a discarded draft is kept before it is deleted:
// MF_CREATIVE_DISCARD_PURGE_AFTER (a Go duration), default DraftTTL.
var DiscardPurgeAfter = discardWindowFromEnv(os.Getenv("MF_CREATIVE_DISCARD_PURGE_AFTER"))

func discardWindowFromEnv(v string) time.Duration {
	if d, err := time.ParseDuration(v); err == nil && d >= time.Hour {
		return d
	}
	return DraftTTL
}

// MarkDiscarded records the discard of a draft that was never approved, and makes its files
// expire at the end of the window (sooner only, never later). An approved or unknown version
// is left as it is; ok reports whether the mark was made.
func (s *Service) MarkDiscarded(ctx context.Context, tenantID, id uuid.UUID, window time.Duration) (bool, error) {
	v, err := s.db.CreativeVersion.Query().
		Where(creativeversion.ID(id), creativeversion.TenantID(tenantID), creativeversion.ApprovedAtIsNil()).
		Only(ctx)
	if ent.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	now := s.nowFn().UTC()
	meta := copyMap(v.Metadata)
	meta[metaDiscardedAt] = now.Format(time.RFC3339)
	meta[metaDiscardPurgeAt] = now.Add(window).Format(time.RFC3339)
	n, err := s.db.CreativeVersion.Update().
		Where(creativeversion.ID(id), creativeversion.TenantID(tenantID), creativeversion.ApprovedAtIsNil()).
		SetMetadata(meta).Save(ctx)
	if err != nil || n == 0 {
		return false, err
	}
	audit.Tenant(ctx, s.db, s.logger, tenantID, AuditVersionDiscarded, "creative_version", &id,
		map[string]any{"brief_id": v.BriefID.String(), "purge_at": meta[metaDiscardPurgeAt]})
	// Discarded media goes at once from every store (owner 2026-11-30); the version row stays for
	// the window so it still shows under "Discarded and replaced". A file the store cannot delete
	// now keeps expires_at now, so the hourly purge retries it.
	_, err = s.db.CreativeAsset.Update().
		Where(creativeasset.VersionID(id), creativeasset.PurgedAtIsNil()).
		SetExpiresAt(now).Save(ctx)
	if err != nil {
		return true, err
	}
	s.purgeVersionFiles(ctx, tenantID, id)
	return true, nil
}

// discardedAt reads the discard time of a version ("" or unreadable: zero).
func discardedAt(meta map[string]any) time.Time {
	t, _ := time.Parse(time.RFC3339, str(meta[metaDiscardedAt]))
	return t
}

// actedOnSince is how much later than the discard a version may be updated and still count as
// untouched (the discard's own write and a job callback settling at the same moment).
const actedOnSince = time.Minute

// PurgeDiscarded hard deletes discarded drafts whose window is over, that nobody acted on since
// and whose files are all gone: the asset rows, the version, and the brief when it has no other
// version left. It returns how many versions went.
func (p *Purger) PurgeDiscarded(ctx context.Context, window time.Duration) (int, error) {
	now := p.nowFn().UTC()
	rows, err := p.db.CreativeVersion.Query().
		Where(creativeversion.ApprovedAtIsNil(), func(s *entsql.Selector) {
			col := s.C(creativeversion.FieldMetadata)
			// Each discard stores its own purge time (the tenant's window, or now for a permanent
			// delete); an older discard without one uses the global window. The builder numbers
			// the arguments for Postgres ($n); a raw "?" was sent as is.
			s.Where(entsql.P(func(b *entsql.Builder) {
				b.WriteString("(" + col + "->>'" + metaDiscardedAt + "') IS NOT NULL AND COALESCE((" + col + "->>'" + metaDiscardPurgeAt +
					"')::timestamptz, (" + col + "->>'" + metaDiscardedAt + "')::timestamptz + make_interval(secs => ")
				b.Arg(window.Seconds())
				b.WriteString(")) < ")
				b.Arg(now)
			}))
		}).
		Limit(purgeBatch).All(ctx)
	if err != nil {
		return 0, err
	}
	done := 0
	for _, v := range rows {
		at := discardedAt(v.Metadata)
		if at.IsZero() || v.UpdatedAt.After(at.Add(actedOnSince)) {
			continue // acted on after the discard: kept
		}
		live, err := p.db.CreativeAsset.Query().
			Where(creativeasset.VersionID(v.ID), creativeasset.PurgedAtIsNil()).Exist(ctx)
		if err != nil {
			return done, err
		}
		if live {
			continue // the file purge removes them first; next pass
		}
		if err := p.deleteVersion(ctx, v); err != nil {
			p.logger.Warn("discarded draft not deleted", zap.String("version_id", v.ID.String()), zap.Error(err))
			continue
		}
		done++
	}
	return done, nil
}

func (p *Purger) deleteVersion(ctx context.Context, v *ent.CreativeVersion) error {
	tx, err := p.db.Tx(ctx)
	if err != nil {
		return err
	}
	if _, err := tx.CreativeAsset.Delete().Where(creativeasset.VersionID(v.ID)).Exec(ctx); err != nil {
		_ = tx.Rollback()
		return err
	}
	n, err := tx.CreativeVersion.Delete().
		Where(creativeversion.ID(v.ID), creativeversion.ApprovedAtIsNil(), creativeversion.UpdatedAtLTE(v.UpdatedAt)).
		Exec(ctx)
	if err != nil || n == 0 {
		_ = tx.Rollback()
		return err // n == 0: changed meanwhile, kept
	}
	others, err := tx.CreativeVersion.Query().Where(creativeversion.BriefID(v.BriefID)).Exist(ctx)
	if err != nil {
		_ = tx.Rollback()
		return err
	}
	if !others {
		if _, err := tx.CreativeBrief.Delete().Where(creativebrief.ID(v.BriefID)).Exec(ctx); err != nil {
			_ = tx.Rollback()
			return err
		}
	}
	return tx.Commit()
}

// archiveIfDone moves a brief to archived once none of its versions is still live (every one
// discarded or failed), so the Studio's Current list only shows work in progress.
func (s *Service) archiveIfDone(ctx context.Context, tenantID, briefID uuid.UUID) {
	live, err := s.db.CreativeVersion.Query().
		Where(creativeversion.BriefID(briefID), creativeversion.TenantID(tenantID),
			creativeversion.StatusNotIn(StatusRejected, StatusFailed)).Exist(ctx)
	if err != nil || live {
		return
	}
	_ = s.db.CreativeBrief.Update().
		Where(creativebrief.ID(briefID), creativebrief.TenantID(tenantID), creativebrief.Status("active")).
		SetStatus("archived").Exec(ctx)
}

// BriefDeleted is the status of a brief its admin deleted permanently; the hourly purge removes
// its files and rows, and no list shows it meanwhile.
const BriefDeleted = "deleted"

// ErrNotDeletable is a brief that cannot be deleted for good because it is not archived.
var ErrNotDeletable = fmt.Errorf("%w: archive the ad first; only an archived ad can be deleted permanently", ErrConflict)

// ErrBriefInUse is an archived ad that a running boost or Run ads campaign, or a post still on
// its way, needs: its files must stay until that ends.
var ErrBriefInUse = fmt.Errorf("%w: a boost, Run ads campaign or post still uses this ad; end or cancel it first", ErrConflict)

// versionIDs are the ids of a brief's versions.
func (s *Service) versionIDs(ctx context.Context, tenantID, briefID uuid.UUID) ([]uuid.UUID, error) {
	return s.db.CreativeVersion.Query().
		Where(creativeversion.BriefID(briefID), creativeversion.TenantID(tenantID)).IDs(ctx)
}

// publishInFlight are the post states that still read the file.
var publishInFlight = []string{"pending", "uploading", "processing"}

// inUse reports whether a boost or Run ads campaign that is not over uses one of the versions, or a
// post that is scheduled or on its way reads one of their files. Deleting for good is refused then,
// so nothing still in use loses its files.
func (s *Service) inUse(ctx context.Context, tenantID uuid.UUID, versionIDs []uuid.UUID, assets []*ent.CreativeAsset) (bool, error) {
	if len(versionIDs) == 0 {
		return false, nil
	}
	busy, err := s.db.Campaign.Query().
		Where(campaign.TenantID(tenantID), campaign.CreativeVersionIDIn(versionIDs...), campaign.StatusIn(adBusyStatuses...)).Exist(ctx)
	if err != nil || busy || len(assets) == 0 {
		return busy, err
	}
	assetIDs := make([]uuid.UUID, len(assets))
	for i, a := range assets {
		assetIDs[i] = a.ID
	}
	return s.db.PublishJob.Query().
		Where(publishjob.TenantID(tenantID), publishjob.StatusIn(publishInFlight...), publishjob.AssetIDIn(assetIDs...)).Exist(ctx)
}

// DeleteBrief deletes an archived ad for good, at once (owner 2026-11-30, J5): every version,
// approved ones included, every stored file (R2 or the local store) and every asset row, then the
// brief. Posts already on Facebook, Instagram, YouTube or TikTok stay there ("Delete from
// platform" removes those). Refused while a campaign or post still needs the files. When a file
// cannot be deleted nothing is removed and the call fails, so a retry finishes the job; a brief
// left "deleted" by the older hourly path is finished the same way. The handler then ends the
// ad's video shares (EndShares).
func (s *Service) DeleteBrief(ctx context.Context, tenantID, briefID uuid.UUID) error {
	b, err := s.brief(ctx, tenantID, briefID)
	if err != nil {
		return err
	}
	if b.Status != "archived" && b.Status != BriefDeleted {
		return ErrNotDeletable
	}
	ids, err := s.db.CreativeVersion.Query().
		Where(creativeversion.BriefID(briefID), creativeversion.TenantID(tenantID)).IDs(ctx)
	if err != nil {
		return err
	}
	assets, err := s.db.CreativeAsset.Query().
		Where(creativeasset.TenantID(tenantID), creativeasset.VersionIDIn(ids...)).All(ctx)
	if err != nil {
		return err
	}
	busy, err := s.inUse(ctx, tenantID, ids, assets)
	if err != nil {
		return err
	}
	if busy {
		return ErrBriefInUse
	}
	if s.files == nil {
		return ErrFilesUnavailable
	}
	for _, a := range assets {
		if a.PurgedAt != nil || a.StorageKey == "" {
			continue
		}
		if err := s.files.Delete(ctx, a.StorageKey); err != nil {
			return fmt.Errorf("%w: %v", ErrFilesUnavailable, err)
		}
	}
	tx, err := s.db.Tx(ctx)
	if err != nil {
		return err
	}
	rollback := func(err error) error { _ = tx.Rollback(); return err }
	if _, err := tx.CreativeAsset.Delete().Where(creativeasset.TenantID(tenantID), creativeasset.VersionIDIn(ids...)).Exec(ctx); err != nil {
		return rollback(err)
	}
	if _, err := tx.CreativeVersion.Delete().Where(creativeversion.TenantID(tenantID), creativeversion.BriefID(briefID)).Exec(ctx); err != nil {
		return rollback(err)
	}
	if _, err := tx.CreativeBrief.Delete().Where(creativebrief.ID(briefID), creativebrief.TenantID(tenantID)).Exec(ctx); err != nil {
		return rollback(err)
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	audit.Tenant(ctx, s.db, s.logger, tenantID, AuditBriefDeleted, "creative_brief", &briefID,
		map[string]any{"versions": len(ids), "files": len(assets), "title": b.Title})
	return nil
}
