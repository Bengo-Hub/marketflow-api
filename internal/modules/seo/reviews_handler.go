package seo

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/testimonial"
	"github.com/bengobox/marketflow-api/internal/httpapi"
	"github.com/bengobox/marketflow-api/internal/integrations/gbp"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
)

// ReviewView is one Google review on the Reviews list.
type ReviewView struct {
	ID         string     `json:"id"`
	Stars      int        `json:"stars"`
	Text       string     `json:"text"`
	AuthorName string     `json:"author_name"`
	ContactID  string     `json:"contact_id,omitempty"`
	CreatedAt  string     `json:"created_at"`
	FollowUpID string     `json:"follow_up_task_id,omitempty"`
	Reply      ReplyState `json:"reply"`
}

func reviewView(t *ent.Testimonial) ReviewView {
	text := t.Body
	if has, ok := t.Metadata[metaHasText].(bool); ok && !has {
		text = ""
	}
	return ReviewView{ID: t.ID.String(), Stars: t.Rating, Text: text, AuthorName: t.AuthorName,
		ContactID: metaString(t, metaContactID), CreatedAt: metaString(t, metaCreated),
		FollowUpID: metaString(t, metaFollowUpID), Reply: replyOf(t)}
}

// ListReviews godoc
// @Summary The tenant's Google reviews with their reply drafts
// @Tags SEO
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Success 200 {object} map[string]interface{}
// @Security bearerAuth
// @Router /seo/reviews [get]
func (h *Handler) ListReviews(w http.ResponseWriter, r *http.Request) {
	tid, ok := tenantOf(w, r)
	if !ok {
		return
	}
	rows, err := h.DB.Testimonial.Query().Where(testimonial.TenantID(tid), testimonial.SourceEQ(SourceGoogle)).
		Order(ent.Desc(testimonial.FieldCreatedAt)).Limit(200).All(r.Context())
	if err != nil {
		h.fail(w, err)
		return
	}
	out := make([]ReviewView, 0, len(rows))
	for _, t := range rows {
		out = append(out, reviewView(t))
	}
	auto := strings.EqualFold(svcconfig.TenantValue(r.Context(), h.DB, tid, KeyAutoReply), "on")
	httpapi.JSON(w, http.StatusOK, map[string]any{"data": out, "auto_reply": auto,
		"can_reply": h.has(r.Context(), tid, FeatureReviewAutoreply)})
}

type replyBody struct {
	Text string `json:"text"`
}

// SaveDraft godoc
// @Summary Save an edited reply without sending it
// @Tags SEO
// @Accept json
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param id path string true "Review id"
// @Success 200 {object} seo.ReviewView
// @Security bearerAuth
// @Router /seo/reviews/{id}/draft [put]
func (h *Handler) SaveDraft(w http.ResponseWriter, r *http.Request) {
	row, body, ok := h.reviewChange(w, r)
	if !ok {
		return
	}
	st := replyOf(row)
	if st.Status == ReplySent {
		httpapi.Error(w, http.StatusConflict, "already_sent", "this reply was sent; send again to change it on Google", nil)
		return
	}
	st.Status, st.Draft, st.Error = ReplyDraft, clipRunes(body.Text, maxReply), ""
	row, err := setReply(r.Context(), row, st)
	if err != nil {
		h.fail(w, err)
		return
	}
	httpapi.JSON(w, http.StatusOK, reviewView(row))
}

// SendReply godoc
// @Summary Send a reply to Google (a sent reply may be sent again to change it)
// @Tags SEO
// @Accept json
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param id path string true "Review id"
// @Success 200 {object} seo.ReviewView
// @Failure 409 {object} httpapi.ErrorResponse
// @Security bearerAuth
// @Router /seo/reviews/{id}/send [post]
func (h *Handler) SendReply(w http.ResponseWriter, r *http.Request) {
	row, body, ok := h.reviewChange(w, r)
	if !ok {
		return
	}
	if h.GBP == nil {
		httpapi.Error(w, http.StatusServiceUnavailable, ProfileUnavailable, "the Business Profile link is not set up on this server", nil)
		return
	}
	text := body.Text
	if strings.TrimSpace(text) == "" {
		text = replyOf(row).Draft
	}
	if strings.TrimSpace(text) == "" {
		httpapi.Error(w, http.StatusBadRequest, "empty_reply", "write a reply first", nil)
		return
	}
	by := "user"
	if u := userOf(r); u != nil {
		by = u.String()
	}
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	row, err := h.reviews().Send(ctx, row, text, by)
	switch {
	case errors.Is(err, ErrWaitingGoogle):
		httpapi.Error(w, http.StatusConflict, ProfileWaitingGoogle, replyOf(row).Error, nil)
	case gbp.NotConnected(err):
		httpapi.Error(w, http.StatusConflict, ProfileNotConnected, replyOf(row).Error, nil)
	case err != nil:
		httpapi.Error(w, http.StatusBadGateway, "reply_failed", replyOf(row).Error, nil)
	default:
		httpapi.JSON(w, http.StatusOK, reviewView(row))
	}
}

// Redraft godoc
// @Summary Ask Vera for a new draft in the review's language
// @Tags SEO
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param id path string true "Review id"
// @Success 200 {object} seo.ReviewView
// @Security bearerAuth
// @Router /seo/reviews/{id}/redraft [post]
func (h *Handler) Redraft(w http.ResponseWriter, r *http.Request) {
	row, _, ok := h.reviewChange(w, r)
	if !ok {
		return
	}
	if h.Drafter == nil {
		httpapi.Error(w, http.StatusServiceUnavailable, "no_writer", "the writer is not set up", nil)
		return
	}
	text := row.Body
	if has, ok := row.Metadata[metaHasText].(bool); ok && !has {
		text = ""
	}
	draft, err := h.Drafter.Draft(r.Context(), row.TenantID, gbp.Review{ID: metaString(row, metaReviewID), Stars: row.Rating, Text: text, AuthorName: row.AuthorName})
	if err != nil {
		httpapi.Error(w, http.StatusBadGateway, "draft_failed", "Vera could not write a reply just now; write one or try again.", nil)
		return
	}
	st := replyOf(row)
	st.Draft, st.Drafted, st.Error = draft, time.Now().UTC().Format(time.RFC3339), ""
	if st.Status != ReplySent {
		st.Status = ReplyDraft
	}
	if row, err = setReply(r.Context(), row, st); err != nil {
		h.fail(w, err)
		return
	}
	httpapi.JSON(w, http.StatusOK, reviewView(row))
}

// PutReviewSettings godoc
// @Summary Let Vera send 4 and 5 star replies by herself
// @Description 1 to 3 star reviews always wait for a person. Needs the review replies plan feature.
// @Tags SEO
// @Accept json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Success 200 {object} map[string]bool
// @Security bearerAuth
// @Router /seo/reviews/settings [put]
func (h *Handler) PutReviewSettings(w http.ResponseWriter, r *http.Request) {
	tid, ok := h.manager(w, r)
	if !ok {
		return
	}
	var in struct {
		AutoReply bool `json:"auto_reply"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&in); err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_body", "invalid json", nil)
		return
	}
	v := "off"
	if in.AutoReply {
		v = "on"
	}
	if err := svcconfig.SetTenant(r.Context(), h.DB, tid, KeyAutoReply, v, "Set by the business on the Search page"); err != nil {
		h.fail(w, err)
		return
	}
	httpapi.JSON(w, http.StatusOK, map[string]bool{"auto_reply": in.AutoReply})
}

// reviewChange loads the review a change is about, after the role check; a body is optional.
func (h *Handler) reviewChange(w http.ResponseWriter, r *http.Request) (*ent.Testimonial, replyBody, bool) {
	var body replyBody
	tid, ok := h.manager(w, r)
	if !ok {
		return nil, body, false
	}
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_id", "invalid review id", nil)
		return nil, body, false
	}
	if r.ContentLength != 0 {
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&body); err != nil && r.ContentLength > 0 {
			httpapi.Error(w, http.StatusBadRequest, "invalid_body", "invalid json", nil)
			return nil, body, false
		}
	}
	row, err := h.DB.Testimonial.Query().Where(testimonial.ID(id), testimonial.TenantID(tid), testimonial.SourceEQ(SourceGoogle)).Only(r.Context())
	if err != nil {
		h.fail(w, err)
		return nil, body, false
	}
	return row, body, true
}

func (h *Handler) reviews() *Reviews {
	return &Reviews{DB: h.DB, GBP: h.GBP, Drafter: h.Drafter, HasFeature: h.HasFeature, Logger: h.Logger}
}
