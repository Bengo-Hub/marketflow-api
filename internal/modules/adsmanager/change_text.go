package adsmanager

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/campaign"
	"github.com/bengobox/marketflow-api/internal/httpapi"
	"github.com/bengobox/marketflow-api/internal/platform/compliance"
	"github.com/bengobox/marketflow-api/internal/platform/metakeys"
)

// Changing only the words of a Meta ad that has not started (owner, 1 January 2027: an ad that opens
// WhatsApp said "fill out our quick form"). Meta keeps the words in the creative, so the creative and
// the ad are made again and everything before them stays: campaign, ad set, video, budget and days.
// An ad that has run keeps its words: new ones would send it through Meta's review and its learning
// again, which is a new boost.

// TextInput is the body of POST /ads/boosts/{id}/text. An empty headline keeps the one the ad has.
type TextInput struct {
	Message  string `json:"message"`
	Headline string `json:"headline,omitempty"`
	// OverrideReason is why the words are right as they are, after a compliance_review answer that
	// allows it.
	OverrideReason string `json:"override_reason,omitempty"`
}

// ChangeText handles POST /api/v1/ads/boosts/{id}/text.
//
// @Summary Change the words of a Meta ad that has not started
// @Tags Ads
// @Accept json
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param id path string true "Campaign UUID"
// @Param request body TextInput true "The new words"
// @Success 200 {object} map[string]interface{}
// @Failure 400 {object} httpapi.ErrorResponse
// @Failure 409 {object} httpapi.ErrorResponse
// @Security bearerAuth
// @Router /ads/boosts/{id}/text [post]
func (h *Handler) ChangeText(w http.ResponseWriter, r *http.Request) {
	tid, c, l, ok := h.load(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	if h.CanLaunch != nil && !h.CanLaunch(ctx, tid) {
		httpapi.Error(w, http.StatusForbidden, "forbidden", "only the account owner or an admin can change ads", nil)
		return
	}
	var in TextInput
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<10)).Decode(&in); err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_body", "invalid json", nil)
		return
	}
	in.Message, in.Headline = strings.TrimSpace(in.Message), strings.TrimSpace(in.Headline)
	switch {
	case !canChangeText(c, l.State):
		httpapi.Error(w, http.StatusConflict, "not_changeable", "only an ad MarketFlow launched that has not started can get other words; boost the video again with the new text", nil)
		return
	case in.Message == "":
		httpapi.Error(w, http.StatusBadRequest, "invalid_request", "write the ad text", nil)
		return
	case utf8.RuneCountInString(in.Message) > 2000:
		httpapi.Error(w, http.StatusBadRequest, "invalid_request", "the ad text is at most 2,000 characters", nil)
		return
	case utf8.RuneCountInString(in.Headline) > 60:
		httpapi.Error(w, http.StatusBadRequest, "invalid_request", "the headline is at most 60 characters", nil)
		return
	}
	p := l.Plan
	p.Message = in.Message
	if in.Headline != "" {
		p.Headline = in.Headline
	}
	if p.Message == l.Plan.Message && p.Headline == l.Plan.Headline {
		h.get(w, r, c.ID)
		return
	}
	if !h.wordsPass(w, r, tid, c, p, in.OverrideReason) {
		return
	}
	saved, err := saveText(ctx, h.DB, c, reworded(l, p))
	if err != nil {
		h.fail(w, err)
		return
	}
	if !saved {
		httpapi.Error(w, http.StatusConflict, "conflict", "this ad was changed a moment ago; open it again", nil)
		return
	}
	h.Logger.Info("meta ad words changed", zap.String("campaign", c.ID.String()))
	h.get(w, r, c.ID)
}

// canChangeText reports whether an ad may still get other words: its launch stopped or waits, and it
// never ran. One that is being made right now is left to the worker.
func canChangeText(c *ent.Campaign, st State) bool {
	return Unfinished(c) != nil && (c.Status == CampaignFailed || c.Status == CampaignPaused) && st.LiveAt.IsZero()
}

// wordsPass reads words a person typed for an existing ad as a new boost's are read. False means the
// refusal is answered.
func (h *Handler) wordsPass(w http.ResponseWriter, r *http.Request, tid uuid.UUID, c *ent.Campaign, p storedPlan, reason string) bool {
	words := compliance.Check{TenantID: tid, Subject: "boost", SubjectID: c.CreativeVersionID, Reason: reason,
		Lines: []compliance.Line{{Key: "ad text", Text: p.Message}, {Key: "headline", Text: p.Headline}}}
	if h.AdFacts != nil && h.Compliance != nil && c.CreativeVersionID != nil {
		words.Offering, words.Facts = h.AdFacts(r.Context(), tid, *c.CreativeVersionID)
	}
	return h.Compliance.Allow(w, r, words)
}

// reworded is a launch with new words: what Meta made from the old ones is made again, and the rest
// stays. A launch that stopped stays stopped with its reason, so Try again goes on from there. The
// old ad stays paused on Meta and spends nothing.
func reworded(l stored, p storedPlan) stored {
	st := l.State
	if st.CreativeID != "" {
		st.CreativeID, st.AdID, st.Review, st.Reasons = "", "", "", nil
		st.Extras = append([]ExtraState(nil), st.Extras...)
		for i := range st.Extras {
			st.Extras[i].CreativeID, st.Extras[i].AdID, st.Extras[i].Review = "", "", ""
		}
		if st.Stage == StageFailed {
			st.FailedAt = StageCreative
		} else {
			st.Stage = StageCreative
		}
		st.Attempts, st.NextAt = 0, time.Time{}
	}
	return stored{Plan: p, State: st, Round: l.Round + 1}
}

// saveText stores a launch with new words, unless somebody changed the ad since it was read (saveGoal).
func saveText(ctx context.Context, db *ent.Client, c *ent.Campaign, l stored) (bool, error) {
	set, err := metakeys.Set(map[string]any{"launch": l})
	if err != nil {
		return false, err
	}
	u := db.Campaign.Update().Where(campaign.IDEQ(c.ID), campaign.StatusEQ(c.Status), inRound(l.Round-1)).Modify(set)
	if l.State.AdID == "" {
		u.ClearMetaAdID()
	}
	n, err := u.Save(ctx)
	return n > 0, err
}
