package adsetup

import (
	"context"
	"encoding/json"
	"net/http"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/httpapi"
	"github.com/bengobox/marketflow-api/internal/modules/googleads"
	"github.com/bengobox/marketflow-api/internal/platform/adtier"
	"github.com/bengobox/marketflow-api/internal/platform/googlevideos"
)

// The video setting of a Google campaign (owner, 2026-12-06): how many of the business's own
// YouTube videos each of its asset groups links. The platform's setting, then the tenant's, then
// the campaign's own; the plan caps it. The optimiser links that many on its next run, always
// the channel's videos (googlevideos).

// CampaignVideos is a campaign's video setting as the campaign page shows it.
type CampaignVideos struct {
	Limit  int    `json:"limit"`
	Source string `json:"source"` // default, setting, campaign or plan
	Max    int    `json:"max"`
}

// campaignVideos is a campaign's setting in force.
func (h *Handler) campaignVideos(ctx context.Context, a *ent.ConnectedAccount, campaignID string) CampaignVideos {
	n, src := googlevideos.Limit(ctx, h.DB, a.TenantID, a.Metadata, campaignID, h.Gate.Has(ctx, a.TenantID, adtier.AssetUploads))
	return CampaignVideos{Limit: n, Source: src, Max: googlevideos.GoogleMax}
}

// CampaignVideosInput sets a campaign's own number; a null limit goes back to the setting.
type CampaignVideosInput struct {
	CampaignID string `json:"campaign_id"`
	Limit      *int   `json:"limit"`
}

// withCampaignLimit is the account's campaign map with one campaign's number set or cleared.
func withCampaignLimit(meta map[string]any, campaignID string, limit *int) map[string]any {
	out := map[string]any{}
	if m, ok := meta[googlevideos.MetaCampaignLimits].(map[string]any); ok {
		for k, v := range m {
			out[k] = v
		}
	}
	if limit == nil {
		delete(out, campaignID)
	} else {
		out[campaignID] = *limit
	}
	return out
}

// SetCampaignVideos handles PUT /api/v1/ads-setup/{id}/campaign-videos {campaign_id, limit}: how
// many of the business's own YouTube videos each asset group of the campaign links (0 to 15; null
// goes back to the setting). Owner or admin only. The next optimiser run applies it.
// @Summary Set how many of our videos a Google campaign links
// @Tags Ads
// @Accept json
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param id path string true "Connected Google Ads account id"
// @Param body body CampaignVideosInput true "The campaign and its number"
// @Success 200 {object} CampaignVideos
// @Failure 400 {object} httpapi.ErrorResponse
// @Failure 403 {object} httpapi.ErrorResponse
// @Security bearerAuth
// @Router /ads-setup/{id}/campaign-videos [put]
func (h *Handler) SetCampaignVideos(w http.ResponseWriter, r *http.Request) {
	tid, ok := tenantOf(w, r)
	if !ok {
		return
	}
	if !h.canManage(r.Context(), tid) {
		httpapi.Error(w, http.StatusForbidden, "forbidden", "only the account owner or an admin can change this", nil)
		return
	}
	var in CampaignVideosInput
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&in); err != nil || !digitsOnly(in.CampaignID) {
		httpapi.Error(w, http.StatusBadRequest, "invalid_body", "a numeric campaign_id is required", nil)
		return
	}
	if in.Limit != nil && (*in.Limit < 0 || *in.Limit > googlevideos.GoogleMax) {
		httpapi.Error(w, http.StatusBadRequest, "invalid_limit", "limit is 0 to 15 videos, or null for the setting", nil)
		return
	}
	_, a, ok := h.load(w, r)
	if !ok {
		return
	}
	if a.AccountType != typeGoogle {
		httpapi.Error(w, http.StatusBadRequest, "google_only", "the video setting is for Google Ads campaigns", nil)
		return
	}
	m := withCampaignLimit(a.Metadata, in.CampaignID, in.Limit)
	if err := googleads.PatchMetadata(r.Context(), h.DB, a.ID, map[string]any{googlevideos.MetaCampaignLimits: m}); err != nil {
		h.fail(w, err)
		return
	}
	if a.Metadata == nil {
		a.Metadata = map[string]any{}
	}
	a.Metadata[googlevideos.MetaCampaignLimits] = m
	httpapi.JSON(w, http.StatusOK, h.campaignVideos(r.Context(), a, in.CampaignID))
}
