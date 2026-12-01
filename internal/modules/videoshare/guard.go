package videoshare

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/creativeshare"
	"github.com/bengobox/marketflow-api/internal/ent/predicate"
	"github.com/bengobox/marketflow-api/internal/ent/publishjob"
)

// Share directions and states (schema/creative_share.go).
const (
	DirRequest = "request"
	DirOffer   = "offer"
	DirCode    = "code"

	StatusOpen      = "open"
	StatusClosed    = "closed"
	StatusPending   = "pending"
	StatusActive    = "active"
	StatusDeclined  = "declined"
	StatusCancelled = "cancelled"
	StatusExpired   = "expired"
	StatusRevoked   = "revoked"
	StatusEnded     = "ended"
)

// live is an active share whose time is not up.
func live(now time.Time) []predicate.CreativeShare {
	return []predicate.CreativeShare{
		creativeshare.StatusEQ(StatusActive),
		creativeshare.Or(creativeshare.ExpiresAtIsNil(), creativeshare.ExpiresAtGT(now)),
	}
}

// LiveForAsset is target's live share of the video file assetID, or a not-found error. Publishing
// uses it to post a shared video: the file stays the source's.
func LiveForAsset(ctx context.Context, db *ent.Client, target, assetID uuid.UUID) (*ent.CreativeShare, error) {
	return db.CreativeShare.Query().
		Where(append(live(time.Now()), creativeshare.TargetTenantID(target), creativeshare.AssetID(assetID))...).
		First(ctx)
}

// LiveForVersion is target's live share of the source version versionID, or a not-found error.
func LiveForVersion(ctx context.Context, db *ent.Client, target, versionID uuid.UUID) (*ent.CreativeShare, error) {
	return db.CreativeShare.Query().
		Where(append(live(time.Now()), creativeshare.TargetTenantID(target), creativeshare.VersionID(versionID))...).
		First(ctx)
}

// LiveByID is target's share id while it is live, or a not-found error. The publish worker checks
// it before a waiting post goes out, so a revoked share stops new posts.
func LiveByID(ctx context.Context, db *ent.Client, target, id uuid.UUID) (*ent.CreativeShare, error) {
	return db.CreativeShare.Query().
		Where(append(live(time.Now()), creativeshare.ID(id), creativeshare.TargetTenantID(target))...).
		Only(ctx)
}

// Shared reports whether any business holds a live share of the version, so the media lifecycle
// keeps its file. An error counts as shared: a file is never deleted on a failed read.
func Shared(ctx context.Context, db *ent.Client, versionID uuid.UUID) bool {
	ok, err := db.CreativeShare.Query().
		Where(append(live(time.Now()), creativeshare.VersionID(versionID))...).
		Exist(ctx)
	return err != nil || ok
}

// stopWaitingPosts cancels the target's posts of a share's video that have not started, when the
// share ends. Posts already uploading finish; published posts stay where they are.
func stopWaitingPosts(ctx context.Context, db *ent.Client, s *ent.CreativeShare, why string) int {
	if s.TargetTenantID == nil || s.AssetID == nil {
		return 0
	}
	n, _ := db.PublishJob.Update().
		Where(publishjob.TenantID(*s.TargetTenantID), publishjob.AssetID(*s.AssetID), publishjob.StatusEQ("pending")).
		SetStatus("cancelled").SetError(why).Save(ctx)
	return n
}
