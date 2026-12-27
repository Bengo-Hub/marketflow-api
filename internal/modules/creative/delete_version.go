package creative

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/creativeasset"
	"github.com/bengobox/marketflow-api/internal/ent/creativebrief"
	"github.com/bengobox/marketflow-api/internal/ent/creativeversion"
	"github.com/bengobox/marketflow-api/internal/httpapi"
	"github.com/bengobox/marketflow-api/internal/modules/audit"
)

// Deleting one version permanently (owner, 2026-11-21): an admin removes a draft that was never
// approved, such as an old script, without deleting the whole ad, and it is gone at once: its
// stored files are deleted, then its asset rows and its row, in one transaction. When a file cannot
// be deleted nothing is removed and the call fails, so no file is ever left without its row. The
// brief's last version is never deleted this way (deleting the ad is for that).

// Errors for a version that cannot be deleted on its own.
var (
	ErrVersionApproved = fmt.Errorf("%w: an approved version stays until its own retention ends", ErrConflict)
	ErrLastVersion     = fmt.Errorf("%w: this is the ad's last version; delete the ad instead", ErrConflict)
)

// DeleteVersion deletes a never-approved version now: its files, its asset rows and its row.
func (s *Service) DeleteVersion(ctx context.Context, tenantID, id uuid.UUID) error {
	v, err := s.version(ctx, tenantID, id)
	if err != nil {
		return err
	}
	if v.ApprovedAt != nil {
		return ErrVersionApproved
	}
	others, err := s.db.CreativeVersion.Query().
		Where(creativeversion.BriefID(v.BriefID), creativeversion.TenantID(tenantID), creativeversion.IDNEQ(id)).Count(ctx)
	if err != nil {
		return err
	}
	if others == 0 {
		return ErrLastVersion
	}
	return s.removeVersion(ctx, tenantID, v, AuditVersionDeleted, nil)
}

// ErrVersionInUse is a version a running boost or Run ads campaign, or a scheduled post or one on
// its way, still needs.
var ErrVersionInUse = fmt.Errorf("%w: a boost, Run ads campaign or scheduled post still uses this; end or cancel it first", ErrConflict)

// DeleteForever deletes one version for good, at once, approved or not (owner, 2026-12-07: a poster
// can be deleted like a video). Every stored file goes, then its asset rows and its row (removeVersion).
// Refused while a campaign or a post still uses it (inUse). The ad's last version takes the ad with
// it: it is archived and deleted through DeleteBrief, which checks the whole ad again. Posts already
// on Facebook, Instagram, YouTube or TikTok stay there, and the calendar keeps each one with its
// caption and its link to the platform. It reports whether the ad went too.
func (s *Service) DeleteForever(ctx context.Context, tenantID, id uuid.UUID) (briefDeleted bool, err error) {
	v, err := s.version(ctx, tenantID, id)
	if err != nil {
		return false, err
	}
	assets, err := s.db.CreativeAsset.Query().Where(creativeasset.VersionID(id), creativeasset.TenantID(tenantID)).All(ctx)
	if err != nil {
		return false, err
	}
	busy, err := s.inUse(ctx, tenantID, []uuid.UUID{id}, assets)
	if err != nil {
		return false, err
	}
	if busy {
		return false, ErrVersionInUse
	}
	left := s.db.CreativeVersion.Query().
		Where(creativeversion.BriefID(v.BriefID), creativeversion.TenantID(tenantID), creativeversion.IDNEQ(id))
	if v.ApprovedAt != nil {
		// A finished ad whose only other versions failed, were discarded or were replaced has nothing
		// left to show, so it goes whole (owner, 2026-12-28: "fully delete it").
		left.Where(creativeversion.StatusNotIn(StatusFailed, StatusRejected, StatusSuperseded))
	}
	others, err := left.Count(ctx)
	if err != nil {
		return false, err
	}
	if others > 0 {
		return false, s.removeVersion(ctx, tenantID, v, AuditVersionDeleted, map[string]any{"forever": true, "approved": v.ApprovedAt != nil})
	}
	if err := s.db.CreativeBrief.Update().
		Where(creativebrief.ID(v.BriefID), creativebrief.TenantID(tenantID), creativebrief.StatusNEQ(BriefDeleted)).
		SetStatus("archived").Exec(ctx); err != nil {
		return false, err
	}
	if err := s.DeleteBrief(ctx, tenantID, v.BriefID); err != nil {
		return false, err
	}
	return true, nil
}

// removeVersion deletes a version's stored files, then its asset rows and its row in one
// transaction, and records the audit event. DeleteVersion and Redraw (redraw.go) share it; the
// caller has already checked the version may go. A file that cannot be deleted stops it before
// any row is removed.
func (s *Service) removeVersion(ctx context.Context, tenantID uuid.UUID, v *ent.CreativeVersion, event string, extra map[string]any) error {
	id := v.ID
	if s.files == nil {
		return ErrFilesUnavailable
	}
	assets, err := s.db.CreativeAsset.Query().Where(creativeasset.VersionID(id), creativeasset.TenantID(tenantID)).All(ctx)
	if err != nil {
		return err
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
	if _, err := tx.CreativeAsset.Delete().Where(creativeasset.VersionID(id), creativeasset.TenantID(tenantID)).Exec(ctx); err != nil {
		_ = tx.Rollback()
		return err
	}
	del := tx.CreativeVersion.Delete().Where(creativeversion.ID(id), creativeversion.TenantID(tenantID))
	if v.ApprovedAt == nil {
		// Never-approved when checked: an approval in the meantime keeps the row.
		del.Where(creativeversion.ApprovedAtIsNil())
	}
	if _, err := del.Exec(ctx); err != nil {
		_ = tx.Rollback()
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	details := map[string]any{"brief_id": v.BriefID.String(), "files": len(assets)}
	for k, x := range extra {
		details[k] = x
	}
	audit.Tenant(ctx, s.db, s.logger, tenantID, event, "creative_version", &id, details)
	s.archiveIfDone(ctx, tenantID, v.BriefID)
	return nil
}

// FileDeleter deletes a stored file by key (httpware objectstore).
type FileDeleter interface {
	Delete(ctx context.Context, key string) error
}

// purgeVersionFiles deletes a version's stored files now and marks them purged (owner 2026-11-30:
// discarded media goes at once from every store). Best effort: a file the store cannot delete
// keeps its expires_at, so the hourly purge tries again.
func (s *Service) purgeVersionFiles(ctx context.Context, tenantID, id uuid.UUID) int {
	if s.files == nil {
		return 0
	}
	assets, err := s.db.CreativeAsset.Query().
		Where(creativeasset.VersionID(id), creativeasset.TenantID(tenantID), creativeasset.PurgedAtIsNil()).All(ctx)
	if err != nil {
		return 0
	}
	done := 0
	for _, a := range assets {
		if a.StorageKey != "" {
			if err := s.files.Delete(ctx, a.StorageKey); err != nil {
				s.logger.Warn("discarded file not deleted now; the hourly purge retries", zap.String("asset_id", a.ID.String()), zap.Error(err))
				continue
			}
		}
		if n, err := s.db.CreativeAsset.Update().Where(creativeasset.ID(a.ID), creativeasset.PurgedAtIsNil()).
			SetPurgedAt(s.nowFn()).Save(ctx); err == nil {
			done += n
		}
	}
	return done
}

// WithFiles lets the service delete stored files at once (DeleteVersion); nil turns that off.
func (s *Service) WithFiles(f FileDeleter) *Service {
	s.files = f
	return s
}

// ErrFilesUnavailable means a version's files could not be deleted, so nothing was.
var ErrFilesUnavailable = errors.New("the files could not be deleted right now; nothing was removed, try again")

// DeleteVersion handles DELETE /api/v1/creative/versions/{id}: an admin deletes a never-approved
// version permanently. Its files and rows go in the next hourly purge. 409 for an approved
// version or the ad's last one; 403 for someone who may not approve.
// @Summary Delete a draft version permanently
// @Tags Creative
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param id path string true "Version id"
// @Success 200 {object} map[string]string
// @Failure 403 {object} httpapi.ErrorResponse
// @Failure 409 {object} httpapi.ErrorResponse
// @Security bearerAuth
// @Router /creative/versions/{id} [delete]
func (h *Handler) DeleteVersion(w http.ResponseWriter, r *http.Request) {
	tid, ok := tenantOf(w, r)
	if !ok {
		return
	}
	id, ok := idParam(w, r)
	if !ok {
		return
	}
	if h.canApprove != nil && !h.canApprove(r.Context(), tid) {
		httpapi.Error(w, http.StatusForbidden, "forbidden", "only the account owner or an admin can delete a version permanently", nil)
		return
	}
	if err := h.svc.DeleteVersion(r.Context(), tid, id); err != nil {
		h.fail(w, err)
		return
	}
	httpapi.JSON(w, http.StatusOK, map[string]string{"status": "deleted"})
}
