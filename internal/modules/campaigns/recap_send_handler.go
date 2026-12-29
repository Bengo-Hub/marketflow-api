package campaigns

import (
	"errors"
	"net/http"
	"strings"
	"time"

	authclient "github.com/Bengo-Hub/shared-auth-client"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/httpapi"
	"github.com/bengobox/marketflow-api/internal/platform/compliance"
)

type sendRecapRequest struct {
	SegmentID    string   `json:"segment_id"`
	Year         int      `json:"year"`
	Channels     []string `json:"channels"`
	SMS          string   `json:"sms"`
	EmailSubject string   `json:"email_subject"`
	EmailBody    string   `json:"email_body"`
	// OverrideReason is why the words are right as they are, after a compliance_review answer that
	// says may_override.
	OverrideReason string `json:"override_reason"`
}

// SendRecap handles POST /api/v1/{tenantID}/campaigns/{campaignID}/send-recap
// @Summary Send customers their Year in Review
// @Description Each customer with a year to show gets a link to their own page by SMS or email. Hands the send to notifications-api's broadcast engine (consent, opt-outs, pacing, credits); it waits for approval in Broadcasts. Every message must carry {link}.
// @Tags Campaigns
// @Accept json
// @Produce json
// @Param tenantID path string true "Tenant UUID"
// @Param campaignID path string true "Campaign UUID"
// @Param request body sendRecapRequest true "Year in Review send"
// @Success 200 {object} map[string]interface{}
// @Failure 400 {object} httpapi.ErrorResponse
// @Failure 409 {object} httpapi.ErrorResponse
// @Failure 502 {object} httpapi.ErrorResponse
// @Security bearerAuth
// @Router /{tenantID}/campaigns/{campaignID}/send-recap [post]
func (h *Handler) SendRecap(w http.ResponseWriter, r *http.Request) {
	tenantID, err := uuid.Parse(chi.URLParam(r, "tenantID"))
	if err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_tenant", "invalid tenant ID", nil)
		return
	}
	campaignID, err := uuid.Parse(chi.URLParam(r, "campaignID"))
	if err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_id", "invalid campaign ID", nil)
		return
	}
	var req sendRecapRequest
	if err := httpapi.DecodeJSON(r, &req); err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_body", "invalid request body", nil)
		return
	}
	in := SendRecapInput{TenantID: tenantID, CampaignID: campaignID, Year: req.Year, Channels: req.Channels,
		SMS: req.SMS, EmailSubject: req.EmailSubject, EmailBody: req.EmailBody}
	if sid := strings.TrimSpace(req.SegmentID); sid != "" {
		segmentID, err := uuid.Parse(sid)
		if err != nil {
			httpapi.Error(w, http.StatusBadRequest, "invalid_segment", "invalid segment_id", nil)
			return
		}
		in.SegmentID = &segmentID
	}
	if !h.Compliance.Allow(w, r, compliance.Check{TenantID: tenantID, Subject: "campaign", SubjectID: &campaignID, Reason: req.OverrideReason,
		Lines: []compliance.Line{{Key: "sms", Text: req.SMS}, {Key: "email subject", Text: req.EmailSubject}, {Key: "email", Text: req.EmailBody}}}) {
		return
	}
	if claims, ok := authclient.ClaimsFromContext(r.Context()); ok && claims != nil {
		in.RequestedBy = claims.Email
	}
	res, err := h.service.SendRecap(r.Context(), in)
	switch {
	case err == nil:
	case errors.Is(err, ErrRecapNoLink), errors.Is(err, ErrRecapChannel):
		httpapi.Error(w, http.StatusBadRequest, "invalid_body", err.Error(), nil)
		return
	case errors.Is(err, ErrRecapSeason), errors.Is(err, ErrRecapOff), errors.Is(err, ErrRecapWhatsApp):
		httpapi.Error(w, http.StatusConflict, "not_open", err.Error(), nil)
		return
	default:
		h.logger.Error("failed to hand the year in review send to the broadcast engine", zap.Error(err))
		httpapi.Error(w, http.StatusBadGateway, "send_recap_failed", err.Error(), nil)
		return
	}
	httpapi.JSON(w, http.StatusOK, map[string]any{
		"campaign_id":  campaignID.String(),
		"broadcast_id": res.BroadcastID,
		"year":         res.Year,
		"status":       res.Status, // pending_approval: approve it in notifications-ui Broadcasts
	})
}

// RecapOptions handles GET /api/v1/campaigns/year-in-review: the season's year, whether sends
// are open, and the channels the send dialog may offer (WhatsApp once its template is approved).
// @Summary Year in Review send options
// @Tags Campaigns
// @Produce json
// @Success 200 {object} RecapOptions
// @Security bearerAuth
// @Router /campaigns/year-in-review [get]
func (h *Handler) RecapOptions(w http.ResponseWriter, _ *http.Request) {
	httpapi.JSON(w, http.StatusOK, h.service.RecapOptions(time.Now()))
}
