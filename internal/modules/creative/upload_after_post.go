package creative

import (
	"context"
	"encoding/json"
	"time"

	entsql "entgo.io/ent/dialect/sql"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/campaign"
	"github.com/bengobox/marketflow-api/internal/ent/creativeasset"
	"github.com/bengobox/marketflow-api/internal/ent/creativeversion"
	"github.com/bengobox/marketflow-api/internal/ent/publishjob"
	"github.com/bengobox/marketflow-api/internal/modules/videoshare"
)

// An owner's upload is deleted once it is posted (owner, 2026-12-05: "the uploaded media is
// deleted immediately once posted"). The owner has the original on their own device, so there is
// no countdown and no "download a copy" email: as soon as every post of the uploaded video or
// poster is published, all its stored files (the file, its 9:16 copies, its thumbnail) are deleted
// and the version is marked media_deleted_at, which the Studio card shows instead of a player.

// MetaMediaDeletedAt marks a version whose files were deleted after posting (RFC 3339).
const MetaMediaDeletedAt = "media_deleted_at"

// uploadPostsDone reports whether every post of an upload is out: at least one published, none
// still waiting or on its way, none failed (a failed post may be retried and needs the file).
// A cancelled post is left out.
func uploadPostsDone(jobStatuses []string) bool {
	posted := false
	for _, s := range jobStatuses {
		switch s {
		case "published":
			posted = true
		case "cancelled":
		default:
			return false // pending, uploading, processing or failed
		}
	}
	return posted
}

// checkUpload deletes an approved upload's files once its posts are all out. A boost still to
// launch with it, or a live video share, keeps them (the hourly sweep checks again).
func (u *AfterUse) checkUpload(ctx context.Context, a *ent.CreativeAsset, v *ent.CreativeVersion) error {
	if videoshare.Shared(ctx, u.DB, v.ID) {
		return nil
	}
	statuses, err := u.DB.PublishJob.Query().Where(publishjob.TenantID(a.TenantID), publishjob.AssetID(a.ID)).
		Select(publishjob.FieldStatus).Strings(ctx)
	if err != nil {
		return err
	}
	if !uploadPostsDone(statuses) {
		return nil
	}
	busy, err := u.DB.Campaign.Query().
		Where(campaign.TenantID(a.TenantID), campaign.CreativeVersionID(v.ID), campaign.StatusIn(adBusyStatuses...)).Exist(ctx)
	if err != nil || busy {
		return err
	}
	u.deleteUploadFiles(ctx, v.TenantID, v.ID)
	return nil
}

// deleteUploadFiles deletes every live file of the version now (a few tries each) and marks the
// version. A file the store still refuses is set to expire now, so the hourly purge tries again;
// that is logged and never blocks anything.
func (u *AfterUse) deleteUploadFiles(ctx context.Context, tenantID, versionID uuid.UUID) {
	now := u.now().UTC()
	assets, err := u.DB.CreativeAsset.Query().
		Where(creativeasset.TenantID(tenantID), creativeasset.VersionID(versionID), creativeasset.PurgedAtIsNil()).All(ctx)
	if err != nil {
		u.warn("uploaded files not read for deletion", versionID, err)
		return
	}
	for _, a := range assets {
		upd := u.DB.CreativeAsset.Update().Where(creativeasset.ID(a.ID), creativeasset.PurgedAtIsNil())
		if u.Files == nil {
			_ = upd.SetExpiresAt(now).Exec(ctx) // the hourly purge deletes it
			continue
		}
		if err := deleteWithRetry(ctx, u.Files, a.StorageKey); err != nil {
			u.warn("uploaded file not deleted after posting; the hourly purge retries", versionID, err)
			_ = upd.SetExpiresAt(now).Exec(ctx)
			continue
		}
		_ = upd.SetPurgedAt(now).Exec(ctx)
	}
	patch, _ := json.Marshal(map[string]any{MetaMediaDeletedAt: now.Format(time.RFC3339)})
	err = u.DB.CreativeVersion.Update().Where(creativeversion.ID(versionID), creativeversion.TenantID(tenantID)).
		Modify(func(b *entsql.UpdateBuilder) {
			b.Set(creativeversion.FieldMetadata, entsql.ExprFunc(func(x *entsql.Builder) {
				x.WriteString("(COALESCE(" + creativeversion.FieldMetadata + ", '{}'::jsonb) || ")
				x.Arg(string(patch))
				x.WriteString("::jsonb)")
			}))
		}).Exec(ctx)
	if err != nil {
		u.warn("upload not marked deleted after posting", versionID, err)
	}
}

func (u *AfterUse) warn(msg string, versionID uuid.UUID, err error) {
	if u.Logger != nil {
		u.Logger.Warn(msg, zap.String("version_id", versionID.String()), zap.Error(err))
	}
}
