package publishing

import (
	"context"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/creativeasset"
	"github.com/bengobox/marketflow-api/internal/ent/publishjob"
)

// One video goes to a YouTube channel once (owner, 2026-12-01). The dedupe key only stops the
// same file twice; a 9:16 rendition or a reframed copy of the same Studio version is a new file
// of the same video, and the Google Ads batch of 1 Dec 2026 posted a vertical copy of a video the
// channel already had. So every path that queues a YouTube post (Studio, autopilot, WhatsApp
// approve, the Google Ads upload batch) asks OnYouTube first and skips a video already there.

// liveStatuses are the jobs that hold the video on the channel or are on their way there.
var liveStatuses = []string{StatusPending, StatusUploading, StatusProcessing, StatusPublished}

// OnYouTube returns the channel's live job for any file of the asset's creative version (any shape,
// any rendition), nil when the video is not on that channel yet.
func OnYouTube(ctx context.Context, db *ent.Client, tid, accountID, assetID uuid.UUID) (*ent.PublishJob, error) {
	a, err := db.CreativeAsset.Query().Where(creativeasset.IDEQ(assetID)).Select(creativeasset.FieldVersionID).Only(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	files, err := db.CreativeAsset.Query().Where(creativeasset.VersionIDEQ(a.VersionID)).IDs(ctx)
	if err != nil {
		return nil, err
	}
	j, err := db.PublishJob.Query().
		Where(publishjob.TenantIDEQ(tid), publishjob.ConnectedAccountIDEQ(accountID), publishjob.PlatformEQ(YouTube),
			publishjob.AssetIDIn(files...), publishjob.StatusIn(liveStatuses...)).
		Order(ent.Desc(publishjob.FieldCreatedAt)).First(ctx)
	if ent.IsNotFound(err) {
		return nil, nil
	}
	return j, err
}

// VersionsOnYouTube are the creative versions with a live YouTube job on any of the tenant's
// channels, for batch pickers that must offer only videos YouTube does not have yet.
func VersionsOnYouTube(ctx context.Context, db *ent.Client, tid uuid.UUID) (map[uuid.UUID]bool, error) {
	assets, err := db.PublishJob.Query().
		Where(publishjob.TenantIDEQ(tid), publishjob.PlatformEQ(YouTube), publishjob.StatusIn(liveStatuses...)).
		Select(publishjob.FieldAssetID).Strings(ctx)
	if err != nil || len(assets) == 0 {
		return map[uuid.UUID]bool{}, err
	}
	ids := make([]uuid.UUID, 0, len(assets))
	for _, s := range assets {
		if id, perr := uuid.Parse(s); perr == nil {
			ids = append(ids, id)
		}
	}
	vers, err := db.CreativeAsset.Query().Where(creativeasset.IDIn(ids...)).Select(creativeasset.FieldVersionID).All(ctx)
	if err != nil {
		return nil, err
	}
	out := make(map[uuid.UUID]bool, len(vers))
	for _, v := range vers {
		out[v.VersionID] = true
	}
	return out, nil
}
