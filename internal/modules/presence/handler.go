package presence

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	authclient "github.com/Bengo-Hub/shared-auth-client"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/httpapi"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
)

// Handler serves the presence page.
type Handler struct {
	Svc *Service
	// CanManage reports the approving roles (owner, admin): only they draft, approve and push.
	CanManage func(r *http.Request, tid uuid.UUID) bool
	Logger    *zap.Logger
}

// FieldView is one field of a place: the text the profile wants there and, when the last check
// found it different, what the platform shows.
type FieldView struct {
	Key     string `json:"key"`
	Label   string `json:"label"`
	Ours    string `json:"ours"`
	Theirs  string `json:"theirs,omitempty"`
	Differs bool   `json:"differs"`
	Limit   int    `json:"limit,omitempty"`
}

// PlaceView is one place with its capability and last check.
type PlaceView struct {
	Target
	Mode   string      `json:"mode"`
	Note   string      `json:"note"`
	Fields []FieldView `json:"fields"`
	Record *Record     `json:"record,omitempty"`
}

// View is GET /presence.
type View struct {
	Profile      Profile      `json:"profile"`
	Places       []PlaceView  `json:"places"`
	Capabilities []Capability `json:"capabilities"`
	CanManage    bool         `json:"can_manage"`
	Autosync     bool         `json:"autosync"`
	AutosyncPlan bool         `json:"autosync_plan"`
}

func tenantOf(r *http.Request) (uuid.UUID, bool) {
	id, err := uuid.Parse(r.Header.Get("X-Tenant-ID"))
	return id, err == nil && id != uuid.Nil
}

func by(r *http.Request) string {
	if c, ok := authclient.ClaimsFromContext(r.Context()); ok && c != nil && c.Subject != "" {
		return "user:" + c.Subject
	}
	return "user"
}

func (h *Handler) manager(w http.ResponseWriter, r *http.Request) (uuid.UUID, bool) {
	tid, ok := tenantOf(r)
	if !ok {
		httpapi.Error(w, http.StatusBadRequest, "invalid_tenant", "missing or invalid X-Tenant-ID header", nil)
		return uuid.Nil, false
	}
	if h.CanManage != nil && !h.CanManage(r, tid) {
		httpapi.Error(w, http.StatusForbidden, "forbidden", "only the account owner or an admin can change this", nil)
		return uuid.Nil, false
	}
	return tid, true
}

// Get handles GET /api/v1/presence: the profile, every place with what it should show, the last
// check of each and the capability rows. It calls no platform.
// @Summary The presence profile and its places
// @Tags Presence
// @Produce json
// @Success 200 {object} View
// @Router /presence [get]
func (h *Handler) Get(w http.ResponseWriter, r *http.Request) {
	tid, ok := tenantOf(r)
	if !ok {
		httpapi.Error(w, http.StatusBadRequest, "invalid_tenant", "missing or invalid X-Tenant-ID header", nil)
		return
	}
	ctx := r.Context()
	t, p, err := h.Svc.Profile(ctx, tid)
	if err != nil {
		h.fail(w, err)
		return
	}
	targets, err := h.Svc.Targets(ctx, tid)
	if err != nil {
		h.fail(w, err)
		return
	}
	recs := Records(t)
	v := View{Profile: p, Places: []PlaceView{}, Capabilities: Capabilities, CanManage: h.CanManage == nil || h.CanManage(r, tid),
		Autosync: strings.EqualFold(svcconfig.Value(ctx, h.Svc.DB, tid, KeyAutosync), "on")}
	v.AutosyncPlan = h.Svc.Gate != nil && h.Svc.Gate(ctx, tid, FeatureAutosync)
	for _, tg := range targets {
		c, _ := CapabilityOf(tg.Platform)
		pv := PlaceView{Target: tg, Mode: c.Mode, Note: c.Note, Fields: []FieldView{}}
		var differs map[string]Diff
		if rec, ok := recs[tg.Key]; ok {
			pv.Record = &rec
			differs = map[string]Diff{}
			for _, d := range rec.Diffs {
				differs[d.Field] = d
			}
		}
		want := Want(tg.Platform, p)
		for _, f := range c.Fields {
			fv := FieldView{Key: f.Key, Label: f.Label, Ours: want.Raw[f.Key], Limit: f.Limit}
			if d, ok := differs[f.Key]; ok {
				fv.Differs, fv.Theirs = true, d.Theirs
			}
			pv.Fields = append(pv.Fields, fv)
		}
		v.Places = append(v.Places, pv)
	}
	httpapi.JSON(w, http.StatusOK, v)
}

type placeReq struct {
	Key    string   `json:"key"`
	Fields []string `json:"fields"`
}

func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(v); err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_request", "invalid JSON body", nil)
		return false
	}
	return true
}

// Check handles POST /api/v1/presence/check {key}: reads one place now.
// @Summary Read one place now and list what differs
// @Tags Presence
// @Produce json
// @Success 200 {object} Record
// @Router /presence/check [post]
func (h *Handler) Check(w http.ResponseWriter, r *http.Request) {
	tid, ok := h.manager(w, r)
	var in placeReq
	if !ok || !decode(w, r, &in) {
		return
	}
	rec, err := h.Svc.Check(r.Context(), tid, strings.TrimSpace(in.Key))
	if err != nil {
		h.fail(w, err)
		return
	}
	httpapi.JSON(w, http.StatusOK, rec)
}

// Push handles POST /api/v1/presence/push {key, fields}: writes the chosen fields (every
// difference when none are named) and reads the place back to confirm.
// @Summary Push the presence profile to one place
// @Tags Presence
// @Produce json
// @Success 200 {object} Record
// @Router /presence/push [post]
func (h *Handler) Push(w http.ResponseWriter, r *http.Request) {
	tid, ok := h.manager(w, r)
	var in placeReq
	if !ok || !decode(w, r, &in) {
		return
	}
	rec, err := h.Svc.Push(r.Context(), tid, strings.TrimSpace(in.Key), in.Fields, by(r))
	if err != nil && rec.Platform == "" {
		h.fail(w, err)
		return
	}
	// A refused write or read is in the record, which the page shows.
	httpapi.JSON(w, http.StatusOK, rec)
}

func (h *Handler) fail(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, ErrNoIdentity):
		httpapi.Error(w, http.StatusServiceUnavailable, "identity_unavailable", err.Error(), nil)
	case errors.Is(err, ErrNoTarget):
		httpapi.Error(w, http.StatusNotFound, "not_found", err.Error(), nil)
	case errors.Is(err, ErrGuideOnly):
		httpapi.Error(w, http.StatusConflict, "guide_only", err.Error(), nil)
	case errors.Is(err, ErrLength), errors.Is(err, ErrTooLong), errors.Is(err, ErrEmpty):
		httpapi.Error(w, http.StatusBadRequest, "invalid_bio", err.Error(), nil)
	default:
		if h.Logger != nil {
			h.Logger.Warn("presence", zap.Error(err))
		}
		httpapi.Error(w, http.StatusBadGateway, "unavailable", "this could not be done right now; try again shortly", nil)
	}
}

// lengthParam is the {length} of a bio route.
func lengthParam(r *http.Request) string {
	return strings.ToLower(strings.TrimSpace(chi.URLParam(r, "length")))
}
