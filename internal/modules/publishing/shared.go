package publishing

import (
	"context"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/creativeasset"
	"github.com/bengobox/marketflow-api/internal/ent/creativeversion"
	"github.com/bengobox/marketflow-api/internal/modules/videoshare"
)

// A business may post a video another business shares with it (videoshare, owner 2026-12-01).
// The post's job belongs to the posting business (its accounts, its calendar), while the file
// stays the source's: the job's metadata names the share and the source, and the worker reads
// the file from there.
const (
	metaShareID      = "share_id"
	metaSourceTenant = "source_tenant_id"
)

// assetOwner is the business whose video assetID is, as tid may use it: tid itself when the file
// is its own, else the source of tid's live share of it (share set). Anything else is not found.
func assetOwner(ctx context.Context, db *ent.Client, tid, assetID uuid.UUID) (uuid.UUID, *ent.CreativeShare, error) {
	own, err := db.CreativeAsset.Query().Where(creativeasset.IDEQ(assetID), creativeasset.TenantIDEQ(tid)).Exist(ctx)
	if err != nil {
		return uuid.Nil, nil, err
	}
	if own {
		return tid, nil, nil
	}
	sh, err := videoshare.LiveForAsset(ctx, db, tid, assetID)
	if err != nil {
		return uuid.Nil, nil, err
	}
	return sh.SourceTenantID, sh, nil
}

// versionOwner is assetOwner for a version: tid's own, else a live share's source.
func versionOwner(ctx context.Context, db *ent.Client, tid, versionID uuid.UUID) (uuid.UUID, *ent.CreativeShare, error) {
	own, err := db.CreativeVersion.Query().Where(creativeversion.IDEQ(versionID), creativeversion.TenantIDEQ(tid)).Exist(ctx)
	if err != nil {
		return uuid.Nil, nil, err
	}
	if own {
		return tid, nil, nil
	}
	sh, err := videoshare.LiveForVersion(ctx, db, tid, versionID)
	if err != nil {
		return uuid.Nil, nil, err
	}
	return sh.SourceTenantID, sh, nil
}

// jobOwner is the business whose file a job posts, and the share it goes through (uuid.Nil when
// the file is the job's own business's).
func jobOwner(row *ent.PublishJob) (owner, share uuid.UUID) {
	owner = row.TenantID
	if s, ok := row.Metadata[metaSourceTenant].(string); ok {
		if id, err := uuid.Parse(s); err == nil {
			owner = id
		}
	}
	if s, ok := row.Metadata[metaShareID].(string); ok {
		share, _ = uuid.Parse(s)
	}
	return owner, share
}
