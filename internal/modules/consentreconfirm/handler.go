package consentreconfirm

import (
	"encoding/json"
	"errors"
	"net/http"

	authclient "github.com/Bengo-Hub/shared-auth-client"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/httpapi"
)

// Handler serves the Settings card and the public confirm page.
type Handler struct {
	Svc *Service
	// CanStart reports whether the caller may start the send (tenant admins); nil allows it, the
	// write gate still guards the POST.
	CanStart func(r *http.Request, tenantID uuid.UUID) bool
}

func tenantOf(r *http.Request) (uuid.UUID, bool) {
	id, err := uuid.Parse(r.Header.Get("X-Tenant-ID"))
	return id, err == nil && id != uuid.Nil
}

// Preview handles GET /api/v1/contacts/consent-reconfirm: how many contacts would be asked, by
// which channel, the progress of earlier sends and the message itself.
// @Summary Preview the consent check
// @Tags Contacts
// @Produce json
// @Success 200 {object} Preview
// @Router /contacts/consent-reconfirm [get]
func (h *Handler) Preview(w http.ResponseWriter, r *http.Request) {
	tid, ok := tenantOf(r)
	if !ok {
		httpapi.Error(w, http.StatusBadRequest, "invalid_tenant", "missing or invalid X-Tenant-ID header", nil)
		return
	}
	p, err := h.Svc.Preview(r.Context(), tid)
	if err != nil {
		h.Svc.log().Error("consent check preview", zap.Error(err))
		httpapi.Error(w, http.StatusInternalServerError, "internal_error", "could not read the contacts", nil)
		return
	}
	if p.CanStart && h.CanStart != nil && !h.CanStart(r, tid) {
		p.CanStart = false
	}
	httpapi.JSON(w, http.StatusOK, p)
}

// Start handles POST /api/v1/contacts/consent-reconfirm/start (tenant admins): queues the
// requests; the worker sends them in batches under the daily cap.
// @Summary Start the consent check
// @Tags Contacts
// @Produce json
// @Success 202 {object} StartResult
// @Failure 409 {object} httpapi.ErrorResponse
// @Router /contacts/consent-reconfirm/start [post]
func (h *Handler) Start(w http.ResponseWriter, r *http.Request) {
	tid, ok := tenantOf(r)
	if !ok {
		httpapi.Error(w, http.StatusBadRequest, "invalid_tenant", "missing or invalid X-Tenant-ID header", nil)
		return
	}
	by := "user"
	if c, ok := authclient.ClaimsFromContext(r.Context()); ok && c != nil && c.Subject != "" {
		by = "user:" + c.Subject
	}
	res, err := h.Svc.Start(r.Context(), tid, by)
	switch {
	case err == nil:
		httpapi.JSON(w, http.StatusAccepted, res)
	case errors.Is(err, ErrRunning), errors.Is(err, ErrNobody), errors.Is(err, ErrOff):
		httpapi.Error(w, http.StatusConflict, "not_started", err.Error(), nil)
	default:
		h.Svc.log().Error("consent check start", zap.Error(err))
		httpapi.Error(w, http.StatusInternalServerError, "internal_error", "could not start the consent check", nil)
	}
}

// PublicView handles the public GET /api/v1/public/consent/{token}: what the person's link points
// at. Nothing changes.
// @Summary Read a consent request
// @Tags Public
// @Produce json
// @Param token path string true "Link token"
// @Success 200 {object} PublicRequest
// @Failure 404 {object} httpapi.ErrorResponse
// @Router /public/consent/{token} [get]
func (h *Handler) PublicView(w http.ResponseWriter, r *http.Request) {
	out, err := h.Svc.View(r.Context(), chi.URLParam(r, "token"))
	if err != nil {
		httpapi.Error(w, http.StatusNotFound, "invalid_link", ErrLink.Error(), nil)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	httpapi.JSON(w, http.StatusOK, out)
}

type answerBody struct {
	Answer string `json:"answer"`
}

// PublicAnswer handles the public POST /api/v1/public/consent/{token} {answer: yes|no}: the
// person's choice, recorded once.
// @Summary Answer a consent request
// @Tags Public
// @Accept json
// @Produce json
// @Param token path string true "Link token"
// @Success 200 {object} PublicRequest
// @Failure 404 {object} httpapi.ErrorResponse
// @Failure 409 {object} httpapi.ErrorResponse
// @Router /public/consent/{token} [post]
func (h *Handler) PublicAnswer(w http.ResponseWriter, r *http.Request) {
	var b answerBody
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024)).Decode(&b); err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_body", "answer must be yes or no", nil)
		return
	}
	out, err := h.Svc.Answer(r.Context(), chi.URLParam(r, "token"), b.Answer)
	switch {
	case err == nil:
		httpapi.JSON(w, http.StatusOK, out)
	case errors.Is(err, ErrAnswered):
		httpapi.Error(w, http.StatusConflict, "already_answered", ErrAnswered.Error(), nil)
	case errors.Is(err, ErrLink):
		httpapi.Error(w, http.StatusNotFound, "invalid_link", ErrLink.Error(), nil)
	default:
		h.Svc.log().Error("consent answer", zap.Error(err))
		httpapi.Error(w, http.StatusInternalServerError, "internal_error", "could not record your choice; try again", nil)
	}
}
