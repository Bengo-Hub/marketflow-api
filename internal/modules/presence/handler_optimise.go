package presence

import (
	"errors"
	"net/http"
	"strings"

	"github.com/bengobox/marketflow-api/internal/httpapi"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
)

// OptimiseView is the Business Profile card: the last result and what runs by itself.
type OptimiseView struct {
	Available      bool          `json:"available"` // ordering's Business Profile routes are configured
	Result         *Optimisation `json:"result,omitempty"`
	WeeklyPost     bool          `json:"weekly_post"`
	WeeklyPostPlan bool          `json:"weekly_post_plan"`
	CanManage      bool          `json:"can_manage"`
}

// Google handles GET /api/v1/presence/google. It calls no platform.
// @Summary The Business Profile's health and automatic work
// @Tags Presence
// @Produce json
// @Success 200 {object} OptimiseView
// @Router /presence/google [get]
func (h *Handler) Google(w http.ResponseWriter, r *http.Request) {
	tid, ok := tenantOf(r)
	if !ok {
		httpapi.Error(w, http.StatusBadRequest, "invalid_tenant", "missing or invalid X-Tenant-ID header", nil)
		return
	}
	ctx := r.Context()
	t, err := h.Svc.DB.Tenant.Get(ctx, tid)
	if err != nil {
		h.fail(w, err)
		return
	}
	v := OptimiseView{Available: h.Svc.Google != nil, CanManage: h.CanManage == nil || h.CanManage(r, tid),
		WeeklyPost: strings.EqualFold(svcconfig.Value(ctx, h.Svc.DB, tid, KeyWeeklyPost), "on")}
	v.WeeklyPostPlan = h.Svc.Gate != nil && h.Svc.Gate(ctx, tid, FeaturePosts)
	if o, ok := ReadOptimisation(t); ok {
		v.Result = &o
	}
	httpapi.JSON(w, http.StatusOK, v)
}

// GoogleCheck handles POST /api/v1/presence/google/check {add_services}: scores the profile now
// and, when asked, adds the offers it does not show yet as services.
// @Summary Check the Business Profile now
// @Tags Presence
// @Produce json
// @Success 200 {object} Optimisation
// @Router /presence/google/check [post]
func (h *Handler) GoogleCheck(w http.ResponseWriter, r *http.Request) {
	tid, ok := h.manager(w, r)
	var in struct {
		AddServices bool `json:"add_services"`
	}
	if !ok || !decode(w, r, &in) {
		return
	}
	o, err := h.Svc.Optimise(r.Context(), tid, Allowed{Sync: in.AddServices})
	if err != nil {
		h.failGoogle(w, err)
		return
	}
	httpapi.JSON(w, http.StatusOK, o)
}

// GoogleHoliday handles PUT /api/v1/presence/google/holidays {date, choice, open, close}.
// @Summary Say whether the business opens on a holiday
// @Tags Presence
// @Produce json
// @Success 200 {object} Optimisation
// @Router /presence/google/holidays [put]
func (h *Handler) GoogleHoliday(w http.ResponseWriter, r *http.Request) {
	tid, ok := h.manager(w, r)
	var in struct {
		Date   string `json:"date"`
		Choice string `json:"choice"`
		Open   string `json:"open"`
		Close  string `json:"close"`
	}
	if !ok || !decode(w, r, &in) {
		return
	}
	o, err := h.Svc.SetHoliday(r.Context(), tid, strings.TrimSpace(in.Date), in.Choice, in.Open, in.Close)
	if err != nil {
		h.failGoogle(w, err)
		return
	}
	httpapi.JSON(w, http.StatusOK, o)
}

// SetWeeklyPost handles PUT /api/v1/presence/google/weekly-post {on}: the business's consent to one
// written update a week. It only takes effect with the plan feature marketflow_gbp_posts.
// @Summary Switch the weekly Business Profile update
// @Tags Presence
// @Produce json
// @Success 200 {object} map[string]interface{}
// @Router /presence/google/weekly-post [put]
func (h *Handler) SetWeeklyPost(w http.ResponseWriter, r *http.Request) {
	tid, ok := h.manager(w, r)
	var in struct {
		On bool `json:"on"`
	}
	if !ok || !decode(w, r, &in) {
		return
	}
	v := "off"
	if in.On {
		v = "on"
	}
	if err := svcconfig.SetTenant(r.Context(), h.Svc.DB, tid, KeyWeeklyPost, v, "Business Profile: post a written update every week"); err != nil {
		h.fail(w, err)
		return
	}
	httpapi.JSON(w, http.StatusOK, map[string]any{"weekly_post": in.On,
		"weekly_post_plan": h.Svc.Gate != nil && h.Svc.Gate(r.Context(), tid, FeaturePosts)})
}

func (h *Handler) failGoogle(w http.ResponseWriter, err error) {
	var oe *OrderingError
	switch {
	case errors.Is(err, ErrNoProfile):
		httpapi.Error(w, http.StatusServiceUnavailable, "not_configured", err.Error(), nil)
	case errors.Is(err, ErrHoliday):
		httpapi.Error(w, http.StatusBadRequest, "invalid_holiday", err.Error(), nil)
	case errors.As(err, &oe) && oe.Code != "":
		httpapi.Error(w, http.StatusConflict, oe.Code, plainError(err), nil)
	default:
		h.fail(w, err)
	}
}
