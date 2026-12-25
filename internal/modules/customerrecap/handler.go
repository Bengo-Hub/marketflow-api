package customerrecap

import (
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/Bengo-Hub/httpware/recap"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent/contact"
	"github.com/bengobox/marketflow-api/internal/httpapi"
)

// Handler serves a customer's public page and the staff preview of it.
type Handler struct {
	Svc *Service
}

// PublicView handles the public GET /api/v1/public/recap/{token}: the business, the customer's
// first name and their year. Nothing changes.
// @Summary Read a customer's Year in Review
// @Tags Public
// @Produce json
// @Param token path string true "Link token"
// @Success 200 {object} Public
// @Failure 404 {object} httpapi.ErrorResponse
// @Failure 502 {object} httpapi.ErrorResponse
// @Router /public/recap/{token} [get]
func (h *Handler) PublicView(w http.ResponseWriter, r *http.Request) {
	out, err := h.Svc.Open(r.Context(), chi.URLParam(r, "token"))
	switch {
	case err == nil:
		w.Header().Set("Cache-Control", "private, no-store")
		httpapi.JSON(w, http.StatusOK, out)
	case errors.Is(err, ErrLink):
		httpapi.Error(w, http.StatusNotFound, "invalid_link", "this link is not valid or has expired", nil)
	case errors.Is(err, ErrNoRecap):
		httpapi.Error(w, http.StatusNotFound, "no_recap", ErrNoRecap.Error(), nil)
	default:
		h.Svc.log().Error("customer recap public view", zap.Error(err))
		httpapi.Error(w, http.StatusBadGateway, "recap_unavailable", "your year could not be loaded just now; try again in a minute", nil)
	}
}

// Preview is a contact's year as their link shows it, and the link itself.
type Preview struct {
	Year int `json:"year"`
	// swaggertype keeps swag from needing --parseDependency for the shared httpware type.
	Recap *recap.Recap `json:"recap" swaggertype:"object"`
	URL   string       `json:"url,omitempty"`
}

// ContactPreview handles GET /api/v1/contacts/{id}/year-in-review?year=: what the contact's link
// would show (recap null when they have nothing for the year), for staff to check before a send.
// @Summary Preview a contact's Year in Review
// @Tags Contacts
// @Produce json
// @Param id path string true "Contact UUID"
// @Param year query int false "Year (the season's year by default)"
// @Success 200 {object} Preview
// @Failure 404 {object} httpapi.ErrorResponse
// @Router /contacts/{id}/year-in-review [get]
func (h *Handler) ContactPreview(w http.ResponseWriter, r *http.Request) {
	tid, err := uuid.Parse(r.Header.Get("X-Tenant-ID"))
	if err != nil || tid == uuid.Nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_tenant", "missing or invalid X-Tenant-ID header", nil)
		return
	}
	cid, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_id", "invalid contact ID", nil)
		return
	}
	year, ok := SeasonYear(time.Now())
	if !ok {
		year = time.Now().Year() - 1
	}
	if raw := r.URL.Query().Get("year"); raw != "" {
		y, err := strconv.Atoi(raw)
		if err != nil || y < 2000 || y > time.Now().Year() {
			httpapi.Error(w, http.StatusBadRequest, "invalid_year", "year must be a past or the current year", nil)
			return
		}
		year = y
	}
	exists, err := h.Svc.DB.Contact.Query().Where(contact.ID(cid), contact.TenantID(tid)).Exist(r.Context())
	if err != nil {
		h.Svc.log().Error("customer recap preview: contact", zap.Error(err))
		httpapi.Error(w, http.StatusInternalServerError, "internal_error", "could not read the contact", nil)
		return
	}
	if !exists {
		httpapi.Error(w, http.StatusNotFound, "not_found", "contact not found", nil)
		return
	}
	rc, err := h.Svc.Compose(r.Context(), tid, cid, year)
	if err != nil {
		h.Svc.log().Error("customer recap preview", zap.Error(err))
		httpapi.Error(w, http.StatusBadGateway, "recap_unavailable", "the year could not be put together just now; try again in a minute", nil)
		return
	}
	out := Preview{Year: year, Recap: rc}
	if rc != nil {
		out.URL, _ = h.Svc.URL(cid, year) // empty without the signing key
	}
	w.Header().Set("Cache-Control", "private, no-store")
	httpapi.JSON(w, http.StatusOK, out)
}

// BusinessYear is the business's year across POS and online orders, for the owner's page.
type BusinessYear struct {
	Year  int          `json:"year"`
	Recap *recap.Recap `json:"recap" swaggertype:"object"`
}

// BusinessView handles GET /api/v1/analytics/year-in-review?year=: the business's year from every
// source that serves one (recap null when none has anything yet). A source that could not answer
// is named in recap.missing. It reads with the analytics permission, like the ROI figures.
// @Summary The business's Year in Review
// @Tags Analytics
// @Produce json
// @Param year query int false "Year (the season's year by default, else the current one)"
// @Success 200 {object} BusinessYear
// @Failure 502 {object} httpapi.ErrorResponse
// @Router /analytics/year-in-review [get]
func (h *Handler) BusinessView(w http.ResponseWriter, r *http.Request) {
	tid, err := uuid.Parse(r.Header.Get("X-Tenant-ID"))
	if err != nil || tid == uuid.Nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_tenant", "missing or invalid X-Tenant-ID header", nil)
		return
	}
	now := time.Now()
	year, ok := SeasonYear(now)
	if !ok {
		year = now.Year()
	}
	if raw := r.URL.Query().Get("year"); raw != "" {
		y, err := strconv.Atoi(raw)
		if err != nil || y < 2000 || y > now.Year() {
			httpapi.Error(w, http.StatusBadRequest, "invalid_year", "year must be a past or the current year", nil)
			return
		}
		year = y
	}
	rc, err := h.Svc.Business(r.Context(), tid, year)
	if err != nil {
		h.Svc.log().Error("business recap", zap.String("tenant_id", tid.String()), zap.Error(err))
		httpapi.Error(w, http.StatusBadGateway, "recap_unavailable", "the year could not be put together just now; try again in a minute", nil)
		return
	}
	w.Header().Set("Cache-Control", "private, no-store")
	httpapi.JSON(w, http.StatusOK, BusinessYear{Year: year, Recap: rc})
}
