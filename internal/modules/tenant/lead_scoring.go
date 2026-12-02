package tenant

import (
	"encoding/json"
	"net/http"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent/serviceconfig"
	"github.com/bengobox/marketflow-api/internal/httpapi"
	"github.com/bengobox/marketflow-api/internal/platform/leadscoring"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
)

// Lead scoring settings (owner, 2026-12-02): the platform's rules are every tenant's default,
// inherited like shared config; a tenant that changes them gets its own row of the setting, and
// Reset goes back to the platform's rules.

// GetLeadScoring handles GET /api/v1/tenant/profile/lead-scoring: the rules that score the tenant's
// leads, whether they are the platform's (inherited), the platform's rules, and the fields and
// tests a rule can use.
// @Summary Lead scoring rules
// @Tags Tenant
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Success 200 {object} map[string]interface{}
// @Security bearerAuth
// @Router /tenant/profile/lead-scoring [get]
func (h *Handler) GetLeadScoring(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := tenantHeader(w, r)
	if !ok {
		return
	}
	h.writeLeadScoring(w, r, tenantID)
}

func (h *Handler) writeLeadScoring(w http.ResponseWriter, r *http.Request, tenantID uuid.UUID) {
	ctx := r.Context()
	own := svcconfig.TenantValue(ctx, h.db, tenantID, leadscoring.Key) != ""
	httpapi.JSON(w, http.StatusOK, map[string]any{
		"rules":     nonNil(leadscoring.Parse(svcconfig.Object(ctx, h.db, tenantID, leadscoring.Key))),
		"platform":  nonNil(leadscoring.Parse(svcconfig.Object(ctx, h.db, uuid.Nil, leadscoring.Key))),
		"inherited": !own,
		"fields":    leadscoring.Fields,
		"ops":       leadscoring.Ops,
		"can_edit":  h.CanApprove == nil || h.CanApprove(ctx, tenantID),
	})
}

func nonNil(r []leadscoring.Rule) []leadscoring.Rule {
	if r == nil {
		return []leadscoring.Rule{}
	}
	return r
}

// PutLeadScoring handles PUT /api/v1/tenant/profile/lead-scoring {"rules": [...]}: the tenant's own
// rules, replacing the platform's for this business (owner or admin). New leads are scored with
// them; existing leads are rescored when they change.
// @Summary Save lead scoring rules
// @Tags Tenant
// @Accept json
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Success 200 {object} map[string]interface{}
// @Failure 400 {object} map[string]interface{}
// @Failure 403 {object} map[string]interface{}
// @Security bearerAuth
// @Router /tenant/profile/lead-scoring [put]
func (h *Handler) PutLeadScoring(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := tenantHeader(w, r)
	if !ok || !h.mayEditScoring(w, r, tenantID) {
		return
	}
	var in struct {
		Rules []leadscoring.Rule `json:"rules"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&in); err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_body", "invalid json", nil)
		return
	}
	for i := range in.Rules {
		in.Rules[i].ID = ""
		in.Rules[i].SortOrder = i
	}
	if err := leadscoring.Validate(in.Rules); err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_rules", err.Error(), nil)
		return
	}
	raw, _ := json.Marshal(map[string]any{"rules": in.Rules})
	if err := svcconfig.SetTenant(r.Context(), h.db, tenantID, leadscoring.Key, string(raw), "This business's own lead scoring rules."); err != nil {
		httpapi.Error(w, http.StatusInternalServerError, "save_failed", "the rules could not be saved", nil)
		return
	}
	h.writeLeadScoring(w, r, tenantID)
}

// ResetLeadScoring handles DELETE /api/v1/tenant/profile/lead-scoring: back to the platform's rules.
// @Summary Reset lead scoring rules to the platform's
// @Tags Tenant
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Success 200 {object} map[string]interface{}
// @Security bearerAuth
// @Router /tenant/profile/lead-scoring [delete]
func (h *Handler) ResetLeadScoring(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := tenantHeader(w, r)
	if !ok || !h.mayEditScoring(w, r, tenantID) {
		return
	}
	if _, err := h.db.ServiceConfig.Delete().
		Where(serviceconfig.ConfigKey(leadscoring.Key), serviceconfig.TenantID(tenantID)).Exec(r.Context()); err != nil {
		httpapi.Error(w, http.StatusInternalServerError, "reset_failed", "the rules could not be reset", nil)
		return
	}
	h.writeLeadScoring(w, r, tenantID)
}

func (h *Handler) mayEditScoring(w http.ResponseWriter, r *http.Request, tenantID uuid.UUID) bool {
	if h.CanApprove != nil && !h.CanApprove(r.Context(), tenantID) {
		httpapi.Error(w, http.StatusForbidden, "forbidden", "only the owner or an admin can change lead scoring", nil)
		return false
	}
	return true
}
