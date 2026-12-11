package contacts

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"

	authclient "github.com/Bengo-Hub/shared-auth-client"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/httpapi"
)

// identityError maps a phase 2 error to its HTTP answer.
func (h *Handler) identityError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, ErrIdentityInvalid):
		httpapi.Error(w, http.StatusBadRequest, "identity_invalid", err.Error(), nil)
	case errors.Is(err, ErrIdentityNotLinked):
		httpapi.Error(w, http.StatusConflict, "identity_not_linked", err.Error(), nil)
	case errors.Is(err, ErrIdentityUnchanged):
		httpapi.Error(w, http.StatusConflict, "identity_unchanged", err.Error(), nil)
	case errors.Is(err, ErrIdentityTaken):
		httpapi.Error(w, http.StatusConflict, "identity_taken", err.Error(), nil)
	case errors.Is(err, ErrIdentityCode):
		httpapi.Error(w, http.StatusUnprocessableEntity, "identity_code_invalid", err.Error(), nil)
	case errors.Is(err, ErrIdentityWait):
		httpapi.Error(w, http.StatusTooManyRequests, "identity_code_wait", err.Error(), nil)
	case errors.Is(err, ErrIdentityUnavailable):
		httpapi.Error(w, http.StatusServiceUnavailable, "identity_unavailable", err.Error(), nil)
	case errors.Is(err, ErrConflictNotFound):
		httpapi.Error(w, http.StatusNotFound, "conflict_not_found", err.Error(), nil)
	default:
		h.logger.Error("identity change failed", zap.Error(err))
		httpapi.Error(w, http.StatusInternalServerError, "identity_failed", "could not change the customer's details", nil)
	}
}

type identityRequest struct {
	Field string `json:"field"` // "email" or "phone"
	Value string `json:"value"`
	Code  string `json:"code,omitempty"`
}

func (h *Handler) identityInput(w http.ResponseWriter, r *http.Request) (uuid.UUID, uuid.UUID, identityRequest, bool) {
	var req identityRequest
	tenantID, err := extractTenantID(r)
	if err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_tenant", "missing or invalid X-Tenant-ID header", nil)
		return uuid.Nil, uuid.Nil, req, false
	}
	contactID, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_id", "invalid contact ID", nil)
		return uuid.Nil, uuid.Nil, req, false
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req); err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_body", "invalid request body", nil)
		return uuid.Nil, uuid.Nil, req, false
	}
	return tenantID, contactID, req, true
}

// StartIdentityChange handles POST /contacts/{id}/identity/start {field, value}: sends a code to
// the new email or phone. Staff ask the customer for it.
func (h *Handler) StartIdentityChange(w http.ResponseWriter, r *http.Request) {
	tenantID, contactID, req, ok := h.identityInput(w, r)
	if !ok {
		return
	}
	if err := h.service.StartIdentityChange(r.Context(), tenantID, contactID, req.Field, req.Value); err != nil {
		h.identityError(w, err)
		return
	}
	httpapi.JSON(w, http.StatusAccepted, map[string]any{"sent": true, "field": req.Field, "expires_in_seconds": int(identityCodeTTL.Seconds())})
}

// ConfirmIdentityChange handles POST /contacts/{id}/identity/confirm {field, value, code}: changes
// the shared person's detail once the code matches.
func (h *Handler) ConfirmIdentityChange(w http.ResponseWriter, r *http.Request) {
	tenantID, contactID, req, ok := h.identityInput(w, r)
	if !ok {
		return
	}
	c, err := h.service.ConfirmIdentityChange(r.Context(), tenantID, contactID, req.Field, req.Value, req.Code)
	if err != nil {
		h.identityError(w, err)
		return
	}
	h.service.ReadThrough(r.Context(), c)
	httpapi.JSON(w, http.StatusOK, c)
}

// IdentityConflicts handles GET /admin/persons/conflicts (platform owner only).
func (h *Handler) IdentityConflicts(w http.ResponseWriter, r *http.Request) {
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
	if offset < 0 {
		offset = 0
	}
	rows, total, err := h.service.ListIdentityConflicts(r.Context(), limit, offset)
	if err != nil {
		h.logger.Error("list identity conflicts", zap.Error(err))
		httpapi.Error(w, http.StatusInternalServerError, "list_failed", "could not list the conflicts", nil)
		return
	}
	httpapi.JSON(w, http.StatusOK, map[string]any{"data": rows, "total": total})
}

// ResolveIdentityConflict handles POST /admin/persons/conflicts/{contactID}/resolve
// {action: keep_phone_person | use_email_person, reason} (platform owner only).
func (h *Handler) ResolveIdentityConflict(w http.ResponseWriter, r *http.Request) {
	contactID, err := uuid.Parse(chi.URLParam(r, "contactID"))
	if err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_id", "invalid contact ID", nil)
		return
	}
	var req struct {
		Action string `json:"action"`
		Reason string `json:"reason"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req); err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_body", "invalid request body", nil)
		return
	}
	if len(req.Reason) < 5 {
		httpapi.Error(w, http.StatusBadRequest, "reason_required", "give a reason of at least 5 characters", nil)
		return
	}
	actor := "unknown"
	if claims, ok := authclient.ClaimsFromContext(r.Context()); ok {
		if claims.Email != "" {
			actor = claims.Email
		} else if claims.Subject != "" {
			actor = claims.Subject
		}
	}
	c, err := h.service.ResolveIdentityConflict(r.Context(), contactID, req.Action, req.Reason, actor)
	if err != nil {
		h.identityError(w, err)
		return
	}
	httpapi.JSON(w, http.StatusOK, map[string]any{"contact_id": c.ID, "person_id": c.PersonID, "action": req.Action})
}
