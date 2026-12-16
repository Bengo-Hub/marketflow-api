package presence

import (
	"net/http"
	"strings"

	"github.com/bengobox/marketflow-api/internal/httpapi"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
)

// bioForm is the facts the writer reads for a bio.
func bioForm(p Profile) map[string]string {
	return map[string]string{"business_name": p.Name.Value, "categories": strings.Join(p.Categories, ", "),
		"town": p.Address.Value, "voice": p.Voice.Value, "current_long_bio": p.Bios.Text(Long)}
}

// DraftBios handles POST /api/v1/presence/bios/draft {lengths}: marketflow-ai's writer drafts the
// bios under the marketing laws from the profile's facts. Nothing is used until it is approved.
// @Summary Draft the bios with the writer
// @Tags Presence
// @Produce json
// @Success 200 {object} Bios
// @Router /presence/bios/draft [post]
func (h *Handler) DraftBios(w http.ResponseWriter, r *http.Request) {
	tid, ok := h.manager(w, r)
	var in struct {
		Lengths []string `json:"lengths"`
	}
	if !ok || !decode(w, r, &in) {
		return
	}
	if len(in.Lengths) == 0 {
		in.Lengths = []string{Short, Medium, Long}
	}
	ctx := r.Context()
	_, p, err := h.Svc.Profile(ctx, tid)
	if err != nil {
		h.fail(w, err)
		return
	}
	derr := Draft(ctx, h.Svc.Writer, tid, p.Bios, in.Lengths, bioForm(p))
	if err := saveBios(ctx, h.Svc.DB, tid, p.Bios); err != nil {
		h.fail(w, err)
		return
	}
	if derr != nil {
		httpapi.JSON(w, http.StatusOK, map[string]any{"bios": p.Bios, "warning": derr.Error()})
		return
	}
	httpapi.JSON(w, http.StatusOK, map[string]any{"bios": p.Bios})
}

// ApproveBio handles PUT /api/v1/presence/bios/{length} {text}: the text (a draft as written or
// edited) becomes the approved version every platform takes.
// @Summary Approve a bio
// @Tags Presence
// @Produce json
// @Success 200 {object} Bios
// @Router /presence/bios/{length} [put]
func (h *Handler) ApproveBio(w http.ResponseWriter, r *http.Request) {
	tid, ok := h.manager(w, r)
	var in struct {
		Text string `json:"text"`
	}
	if !ok || !decode(w, r, &in) {
		return
	}
	ctx := r.Context()
	t, err := h.Svc.DB.Tenant.Get(ctx, tid)
	if err != nil {
		h.fail(w, err)
		return
	}
	b := ReadBios(t)
	if err := b.Approve(lengthParam(r), in.Text, by(r), h.Svc.now()); err != nil {
		h.fail(w, err)
		return
	}
	if err := saveBios(ctx, h.Svc.DB, tid, b); err != nil {
		h.fail(w, err)
		return
	}
	httpapi.JSON(w, http.StatusOK, map[string]any{"bios": b})
}

// SetAutosync handles PUT /api/v1/presence/autosync {on}: the business's own presence.autosync.
// It only takes effect with the plan feature marketflow_profile_autosync.
// @Summary Switch automatic profile sync
// @Tags Presence
// @Produce json
// @Success 200 {object} map[string]interface{}
// @Router /presence/autosync [put]
func (h *Handler) SetAutosync(w http.ResponseWriter, r *http.Request) {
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
	if err := svcconfig.SetTenant(r.Context(), h.Svc.DB, tid, KeyAutosync, v, "Presence profile: push differences automatically"); err != nil {
		h.fail(w, err)
		return
	}
	plan := h.Svc.Gate != nil && h.Svc.Gate(r.Context(), tid, FeatureAutosync)
	httpapi.JSON(w, http.StatusOK, map[string]any{"autosync": in.On, "autosync_plan": plan})
}
