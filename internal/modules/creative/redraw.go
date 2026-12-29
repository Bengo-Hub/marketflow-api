package creative

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/campaign"
	"github.com/bengobox/marketflow-api/internal/ent/creativeasset"
	"github.com/bengobox/marketflow-api/internal/ent/publishjob"
	"github.com/bengobox/marketflow-api/internal/httpapi"
	"github.com/bengobox/marketflow-api/internal/modules/learning"
)

// Redraw with latest (decisions log 163, 2026-12-03). A poster is made again from the same brief,
// words, ticked pictures, size, tactics and remix through the normal "Make a poster" path
// (createPoster), so today's prompts, routes and compositor apply and the scene is generated anew.
// It is charged like a new poster. Once the new version is queued the old one is deleted with the
// DeleteVersion steps (removeVersion): files, asset rows, row, audit. An approved poster may go
// too, unless it is posted, scheduled or running as an ad: a live post points at its file.
//
// A moving poster ("Make it move", kind video, decisions log 176) is redrawn the same way through
// the motion path (createMotion) from its source poster: that poster's current scene and words,
// the same motion, length and quality, with the same in-use and delete rules. It is charged like
// a new moving poster.

// AuditVersionRedrawn is the audit event for the old version a redraw deleted.
const AuditVersionRedrawn = "creative.version_redrawn"

// Redraw errors.
var (
	// ErrPosterInUse: the poster is posted, scheduled or running as an ad.
	ErrPosterInUse = fmt.Errorf("%w: This poster is posted or scheduled; use New poster like this to keep it", ErrConflict)
	// ErrRedrawBusy: the poster is still being made.
	ErrRedrawBusy = fmt.Errorf("%w: this poster is still being made; wait for it to finish", ErrConflict)
)

// posterInUseMessage is the 409 text the Studio shows.
const posterInUseMessage = "This poster is posted or scheduled; use New poster like this to keep it"

// publishLive are the post states that mean posted or scheduled; failed and cancelled posts do not
// keep the poster.
var publishLive = append(append([]string{}, publishInFlight...), "published")

// Redraw makes a poster version again with today's design rules and deletes the old one.
func (s *Service) Redraw(ctx context.Context, tenantID, id uuid.UUID) (*ent.CreativeVersion, error) {
	old, err := s.version(ctx, tenantID, id)
	if err != nil {
		return nil, err
	}
	motion := old.Kind == KindVideo && !isUpload(old)
	if old.Kind != KindPoster && !motion {
		return nil, invalid("only a poster or a moving poster can be redrawn")
	}
	if motion {
		// The source poster may have been deleted or redrawn since: then there is nothing to
		// make the same clip from.
		if old.ParentVersionID == nil {
			return nil, invalid(motionSourceGone)
		}
		if _, err := s.version(ctx, tenantID, *old.ParentVersionID); ent.IsNotFound(err) {
			return nil, invalid(motionSourceGone)
		} else if err != nil {
			return nil, err
		}
	}
	if old.Status == StatusQueued || old.Status == StatusRendering {
		return nil, ErrRedrawBusy
	}
	used, err := s.posterInUse(ctx, tenantID, old)
	if err != nil {
		return nil, err
	}
	if used {
		return nil, ErrPosterInUse
	}
	if s.files == nil {
		return nil, ErrFilesUnavailable // checked first, so the old poster can surely go
	}
	var nv *ent.CreativeVersion
	if motion {
		// A moving poster is made again from the same source poster and settings through the
		// normal "Make it move" path (createMotion): the source's current scene and words, the
		// same motion, length and quality (decisions log 176).
		nv, err = s.createMotion(ctx, tenantID, *old.ParentVersionID, redrawMotionInput(old), map[string]any{"redraw_of": old.ID.String()})
	} else {
		nv, err = s.createPoster(ctx, tenantID, old.BriefID, redrawInput(old), redrawCarry(old))
	}
	if err != nil {
		return nil, err
	}
	if err := s.removeVersion(ctx, tenantID, old, AuditVersionRedrawn, map[string]any{"new_version_id": nv.ID.String()}); err != nil {
		// The new poster is already queued: the old one stays and can be deleted by hand.
		s.logger.Warn("redraw: old poster not deleted", zap.String("version_id", old.ID.String()), zap.Error(err))
	}
	return nv, nil
}

// redrawInput is the old poster's words, size, quality and own photo links.
func redrawInput(old *ent.CreativeVersion) VersionInput {
	c := old.Copy
	return VersionInput{
		Prompt: str(c["prompt"]), Format: old.Format, Tier: old.Tier,
		Headline: str(c["headline"]), Subline: str(c["subline"]), Price: str(c["price"]), CTA: str(c["cta"]),
		PhotoURLs: strs(old.Metadata["photo_urls"]),
		Layout:    str(c["layout"]), Points: strs(c["points"]), AccentWord: str(c["accent_word"]),
	}
}

// motionSourceGone is the 400 text when a moving poster's source poster no longer exists.
const motionSourceGone = "the poster this moving poster was made from is gone; open the current poster and use Make it move"

// redrawMotionInput is the old moving poster's motion, length and quality.
func redrawMotionInput(old *ent.CreativeVersion) MotionInput {
	return MotionInput{Prompt: str(old.Metadata["motion_prompt"]), Seconds: intOf(old.Metadata["seconds"]), Tier: old.Tier}
}

// redrawCarry is the old poster's metadata the new one keeps: the ticked brand pictures, tactics
// and remix, plus where it came from.
func redrawCarry(old *ent.CreativeVersion) map[string]any {
	out := map[string]any{"redraw_of": old.ID.String()}
	for _, k := range []string{metaBrandImageKeys, metaTactics, metaRemix, learning.PlayKey} {
		if v, ok := old.Metadata[k]; ok && v != nil {
			out[k] = v
		}
	}
	return out
}

// posterInUse reports whether a post (pending, uploading, processing or published) uses one of the
// version's files, or an ad campaign that is not over uses the version.
func (s *Service) posterInUse(ctx context.Context, tenantID uuid.UUID, v *ent.CreativeVersion) (bool, error) {
	busy, err := s.db.Campaign.Query().
		Where(campaign.TenantID(tenantID), campaign.CreativeVersionID(v.ID), campaign.StatusIn(adBusyStatuses...)).Exist(ctx)
	if err != nil || busy {
		return busy, err
	}
	ids, err := s.db.CreativeAsset.Query().Where(creativeasset.VersionID(v.ID), creativeasset.TenantID(tenantID)).IDs(ctx)
	if err != nil || len(ids) == 0 {
		return false, err
	}
	return s.db.PublishJob.Query().
		Where(publishjob.TenantID(tenantID), publishjob.AssetIDIn(ids...), publishjob.StatusIn(publishLive...)).Exist(ctx)
}

// Redraw handles POST /api/v1/creative/versions/{id}/redraw: the poster (or moving poster) is made
// again with today's prompts, models and compositor, and the old one is deleted once the new one is
// queued. 409 when it is posted or scheduled; 400 when a moving poster's source poster is gone;
// 402 without AI credits; 403 for someone who may not approve.
// @Summary Redraw a poster with the latest design rules
// @Tags Creative
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param id path string true "Version id"
// @Success 202 {object} map[string]interface{}
// @Failure 402 {object} httpapi.ErrorResponse
// @Failure 403 {object} httpapi.ErrorResponse
// @Failure 409 {object} httpapi.ErrorResponse
// @Security bearerAuth
// @Router /creative/versions/{id}/redraw [post]
func (h *Handler) Redraw(w http.ResponseWriter, r *http.Request) {
	tid, ok := tenantOf(w, r)
	if !ok {
		return
	}
	id, ok := idParam(w, r)
	if !ok {
		return
	}
	if h.canApprove != nil && !h.canApprove(r.Context(), tid) {
		httpapi.Error(w, http.StatusForbidden, "forbidden", "only the account owner or an admin can redraw a poster", nil)
		return
	}
	v, err := h.svc.Redraw(r.Context(), tid, id)
	if errors.Is(err, ErrPosterInUse) {
		httpapi.Error(w, http.StatusConflict, "poster_in_use", posterInUseMessage, nil)
		return
	}
	if err != nil {
		h.fail(w, err)
		return
	}
	httpapi.JSON(w, http.StatusAccepted, v)
}

// replacedVersion is the version a redraw replaces (carry's redraw_of), for the live-drafts count.
func replacedVersion(carry map[string]any) []uuid.UUID {
	if id, err := uuid.Parse(str(carry["redraw_of"])); err == nil {
		return []uuid.UUID{id}
	}
	return nil
}
