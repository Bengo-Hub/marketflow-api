package leads

import (
	"encoding/csv"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/Bengo-Hub/pagination"
	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/httpapi"
	"github.com/bengobox/marketflow-api/internal/modules/audit"
	"github.com/bengobox/marketflow-api/internal/modules/contacts"
	"github.com/bengobox/marketflow-api/internal/platform/leadresponse"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"
)

// Handler handles HTTP requests for leads.
type Handler struct {
	service *Service
	logger  *zap.Logger
}

// NewHandler creates a new lead handler.
func NewHandler(service *Service, logger *zap.Logger) *Handler {
	return &Handler{
		service: service,
		logger:  logger.Named("leads.handler"),
	}
}

type createLeadRequest struct {
	Email                *string        `json:"email"`
	Phone                *string        `json:"phone"`
	FirstName            *string        `json:"first_name"`
	LastName             *string        `json:"last_name"`
	Source               string         `json:"source"`
	CampaignID           *uuid.UUID     `json:"campaign_id"`
	FunnelID             *uuid.UUID     `json:"funnel_id"`
	UTMSource            *string        `json:"utm_source"`
	UTMMedium            *string        `json:"utm_medium"`
	UTMCampaign          *string        `json:"utm_campaign"`
	LeadType             string         `json:"lead_type"`
	Interest             *string        `json:"interest"`
	QualificationAnswers map[string]any `json:"qualification_answers"`
	Metadata             map[string]any `json:"metadata"`
}

type updateLeadRequest struct {
	Email                *string        `json:"email"`
	Phone                *string        `json:"phone"`
	FirstName            *string        `json:"first_name"`
	LastName             *string        `json:"last_name"`
	Status               *string        `json:"status"`
	Score                *int           `json:"score"`
	Interest             *string        `json:"interest"`
	QualificationAnswers map[string]any `json:"qualification_answers"`
	Metadata             map[string]any `json:"metadata"`
}

// Create handles POST /api/v1/leads
// @Summary Create a new lead
// @Description Creates a lead from an ad, funnel, chatbot, or manual entry
// @Tags Leads
// @Accept json
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param request body createLeadRequest true "Lead data"
// @Success 201 {object} map[string]interface{}
// @Failure 400 {object} httpapi.ErrorResponse
// @Failure 500 {object} httpapi.ErrorResponse
// @Security bearerAuth
// @Router /leads [post]
func (h *Handler) Create(w http.ResponseWriter, r *http.Request) {
	tenantID, err := extractTenantID(r)
	if err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_tenant", "missing or invalid X-Tenant-ID header", nil)
		return
	}

	var req createLeadRequest
	if err := httpapi.DecodeJSON(r, &req); err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_body", "invalid request body", nil)
		return
	}

	if req.Source == "" {
		req.Source = "manual"
	}
	if req.LeadType == "" {
		req.LeadType = "customer"
	}

	result, err := h.service.Create(r.Context(), CreateInput{
		TenantID:             tenantID,
		Email:                req.Email,
		Phone:                req.Phone,
		FirstName:            req.FirstName,
		LastName:             req.LastName,
		Source:               req.Source,
		CampaignID:           req.CampaignID,
		FunnelID:             req.FunnelID,
		UTMSource:            req.UTMSource,
		UTMMedium:            req.UTMMedium,
		UTMCampaign:          req.UTMCampaign,
		LeadType:             req.LeadType,
		Interest:             req.Interest,
		QualificationAnswers: req.QualificationAnswers,
		Metadata:             req.Metadata,
		Manual:               true,
	})
	var limitErr *LimitError
	if errors.As(err, &limitErr) {
		httpapi.JSON(w, http.StatusPaymentRequired, limitErr.Body())
		return
	}
	if err != nil {
		h.logger.Error("failed to create lead", zap.Error(err))
		httpapi.Error(w, http.StatusInternalServerError, "create_failed", "failed to create lead", nil)
		return
	}
	if result == nil {
		// A known customer with no lead: the details went on their contact as an activity.
		httpapi.Error(w, http.StatusConflict, contacts.MetaExistingCustomer,
			"This person is already a customer. The details were added to their contact's activity instead of a new lead.", nil)
		return
	}

	httpapi.JSON(w, http.StatusCreated, result)
}

// List handles GET /api/v1/leads
// @Summary List leads
// @Description Returns paginated leads with optional filters
// @Tags Leads
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param status query string false "Filter by status: new, contacted, qualified, converted, lost"
// @Param source query string false "Filter by source: meta_ad, organic, referral, chatbot, whatsapp, manual"
// @Param lead_type query string false "Filter by type: customer, recruit"
// @Param limit query int false "Page size (default 20, max 100)"
// @Param offset query int false "Offset for pagination"
// @Success 200 {object} map[string]interface{}
// @Security bearerAuth
// @Param q query string false "Search name, email or phone"
// @Router /leads [get]
func (h *Handler) List(w http.ResponseWriter, r *http.Request) {
	tenantID, err := extractTenantID(r)
	if err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_tenant", "missing or invalid X-Tenant-ID header", nil)
		return
	}

	status := r.URL.Query().Get("status")
	source := r.URL.Query().Get("source")
	leadType := r.URL.Query().Get("lead_type")

	p := pagination.Parse(r)
	input := ListInput{
		TenantID: tenantID,
		Search:   r.URL.Query().Get("q"),
		Limit:    p.Limit,
		Offset:   p.Offset,
	}
	if status != "" {
		input.Status = &status
	}
	if source != "" {
		input.Source = &source
	}
	if leadType != "" {
		input.LeadType = &leadType
	}
	if fromStr := r.URL.Query().Get("from"); fromStr != "" {
		if t, err := time.Parse(time.RFC3339, fromStr); err == nil {
			input.From = &t
		} else if t, err := time.Parse("2006-01-02", fromStr); err == nil {
			input.From = &t
		}
	}
	if toStr := r.URL.Query().Get("to"); toStr != "" {
		if t, err := time.Parse(time.RFC3339, toStr); err == nil {
			input.To = &t
		} else if t, err := time.Parse("2006-01-02", toStr); err == nil {
			eod := t.Add(24*time.Hour - time.Nanosecond)
			input.To = &eod
		}
	}

	results, total, err := h.service.List(r.Context(), input)
	if err != nil {
		h.logger.Error("failed to list leads", zap.Error(err))
		httpapi.Error(w, http.StatusInternalServerError, "list_failed", "failed to list leads", nil)
		return
	}

	httpapi.JSON(w, http.StatusOK, pagination.NewResponse(results, total, p))
}

// Get handles GET /api/v1/leads/{id}
// @Summary Get a lead by ID
// @Tags Leads
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param id path string true "Lead UUID"
// @Success 200 {object} map[string]interface{}
// @Failure 404 {object} httpapi.ErrorResponse
// @Security bearerAuth
// @Router /leads/{id} [get]
func (h *Handler) Get(w http.ResponseWriter, r *http.Request) {
	tenantID, err := extractTenantID(r)
	if err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_tenant", "missing or invalid X-Tenant-ID header", nil)
		return
	}

	leadID, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_id", "invalid lead ID", nil)
		return
	}

	result, err := h.service.Get(r.Context(), tenantID, leadID)
	if err != nil {
		httpapi.Error(w, http.StatusNotFound, "not_found", "lead not found", nil)
		return
	}

	httpapi.JSON(w, http.StatusOK, result)
}

// Update handles PUT /api/v1/leads/{id}
// @Summary Update a lead
// @Tags Leads
// @Accept json
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param id path string true "Lead UUID"
// @Param request body updateLeadRequest true "Fields to update"
// @Success 200 {object} map[string]interface{}
// @Failure 400 {object} httpapi.ErrorResponse
// @Security bearerAuth
// @Router /leads/{id} [put]
func (h *Handler) Update(w http.ResponseWriter, r *http.Request) {
	tenantID, err := extractTenantID(r)
	if err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_tenant", "missing or invalid X-Tenant-ID header", nil)
		return
	}

	leadID, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_id", "invalid lead ID", nil)
		return
	}

	var req updateLeadRequest
	if err := httpapi.DecodeJSON(r, &req); err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_body", "invalid request body", nil)
		return
	}

	result, err := h.service.Update(r.Context(), tenantID, leadID, UpdateInput{
		Email:                req.Email,
		Phone:                req.Phone,
		FirstName:            req.FirstName,
		LastName:             req.LastName,
		Status:               req.Status,
		Score:                req.Score,
		Interest:             req.Interest,
		QualificationAnswers: req.QualificationAnswers,
		Metadata:             req.Metadata,
	})
	if err != nil {
		h.logger.Error("failed to update lead", zap.Error(err))
		httpapi.Error(w, http.StatusInternalServerError, "update_failed", "failed to update lead", nil)
		return
	}
	// A person moving the lead on (contacted, qualified, converted, lost) is handling it: the
	// follow-up and the assistant stop at once, so nothing automatic contradicts them.
	if req.Status != nil && *req.Status != "" && *req.Status != leadStatusNew {
		if _, err := h.service.TeamTookOver(r.Context(), tenantID, leadID, leadresponse.TakeoverStatus); err != nil {
			h.logger.Warn("stop automatic messages", zap.String("lead", leadID.String()), zap.Error(err))
		} else if fresh, err := h.service.Get(r.Context(), tenantID, leadID); err == nil {
			result = fresh
		}
	}

	httpapi.JSON(w, http.StatusOK, result)
}

const leadStatusNew = "new"

// StopAutomation handles POST /api/v1/leads/{id}/stop-automation: "Stop automatic messages" on
// the lead page. The running follow-ups end now and the assistant stops answering the lead.
// @Summary Stop every automatic message to a lead
// @Tags Leads
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param id path string true "Lead UUID"
// @Success 200 {object} map[string]interface{}
// @Security bearerAuth
// @Router /leads/{id}/stop-automation [post]
func (h *Handler) StopAutomation(w http.ResponseWriter, r *http.Request) {
	tenantID, err := extractTenantID(r)
	if err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_tenant", "missing or invalid X-Tenant-ID header", nil)
		return
	}
	leadID, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_id", "invalid lead ID", nil)
		return
	}
	n, err := h.service.TeamTookOver(r.Context(), tenantID, leadID, leadresponse.TakeoverManual)
	if ent.IsNotFound(err) {
		httpapi.Error(w, http.StatusNotFound, "not_found", "lead not found", nil)
		return
	}
	if err != nil {
		h.logger.Error("stop automatic messages", zap.Error(err))
		httpapi.Error(w, http.StatusInternalServerError, "stop_failed", "could not stop automatic messages", nil)
		return
	}
	httpapi.JSON(w, http.StatusOK, map[string]any{"stopped_follow_ups": n})
}

// Delete handles DELETE /api/v1/leads/{id}
// @Summary Delete a lead (marks as lost)
// @Tags Leads
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param id path string true "Lead UUID"
// @Success 200 {object} map[string]string
// @Security bearerAuth
// @Router /leads/{id} [delete]
func (h *Handler) Delete(w http.ResponseWriter, r *http.Request) {
	tenantID, err := extractTenantID(r)
	if err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_tenant", "missing or invalid X-Tenant-ID header", nil)
		return
	}

	leadID, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_id", "invalid lead ID", nil)
		return
	}

	if err := h.service.Delete(r.Context(), tenantID, leadID); err != nil {
		h.logger.Error("failed to delete lead", zap.Error(err))
		httpapi.Error(w, http.StatusInternalServerError, "delete_failed", "failed to delete lead", nil)
		return
	}

	audit.Tenant(r.Context(), h.service.client, h.logger, tenantID, "lead.marked_lost", "lead", &leadID, nil)
	httpapi.JSON(w, http.StatusOK, map[string]any{"status": "deleted"})
}

// DeletePermanent handles DELETE /api/v1/leads/{id}/permanent: the lead removed for good with its
// meetings (and their Google Calendar events), activities, tasks, chats and follow-ups. Admins
// only (rbac write_gate recordDelete); the plain Delete marks a lead lost.
// @Summary Delete a lead for good
// @Tags Leads
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param id path string true "Lead UUID"
// @Success 200 {object} map[string]interface{}
// @Failure 404 {object} httpapi.ErrorResponse
// @Security bearerAuth
// @Router /leads/{id}/permanent [delete]
func (h *Handler) DeletePermanent(w http.ResponseWriter, r *http.Request) {
	tenantID, err := extractTenantID(r)
	if err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_tenant", "missing or invalid X-Tenant-ID header", nil)
		return
	}
	leadID, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_id", "invalid lead ID", nil)
		return
	}
	warning, err := h.service.DeletePermanent(r.Context(), tenantID, leadID)
	if err != nil {
		if ent.IsNotFound(err) {
			httpapi.Error(w, http.StatusNotFound, "not_found", "lead not found", nil)
			return
		}
		h.logger.Error("failed to delete lead for good", zap.Error(err))
		httpapi.Error(w, http.StatusInternalServerError, "delete_failed", "failed to delete lead", nil)
		return
	}
	audit.Tenant(r.Context(), h.service.client, h.logger, tenantID, "lead.deleted_permanently", "lead", &leadID, nil)
	out := map[string]any{"deleted": true}
	if warning != "" {
		out["calendar_warning"] = warning
	}
	httpapi.JSON(w, http.StatusOK, out)
}

// Export handles GET /api/v1/leads/export
// @Summary Export leads as CSV, PDF or Excel
// @Description Returns leads matching the given filters as a CSV (default), PDF or Excel file. PDF and Excel hold at most 2000 leads.
// @Tags Leads
// @Produce text/csv
// @Produce application/pdf
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param source query string false "Filter by source"
// @Param lead_type query string false "Filter by type"
// @Param from query string false "Start date (RFC3339 or YYYY-MM-DD)"
// @Param to query string false "End date (RFC3339 or YYYY-MM-DD)"
// @Success 200 {file} file "CSV file"
// @Security bearerAuth
// @Param q query string false "Search name, email or phone"
// @Param format query string false "csv (default), pdf or xlsx"
// @Router /leads/export [get]
func (h *Handler) Export(w http.ResponseWriter, r *http.Request) {
	tenantID, err := extractTenantID(r)
	if err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_tenant", "missing or invalid X-Tenant-ID header", nil)
		return
	}

	input := ListInput{
		TenantID: tenantID,
		Search:   r.URL.Query().Get("q"),
	}
	// Same filters as the list, so the file matches what the user is looking at.
	if status := r.URL.Query().Get("status"); status != "" {
		input.Status = &status
	}
	if source := r.URL.Query().Get("source"); source != "" {
		input.Source = &source
	}
	if leadType := r.URL.Query().Get("lead_type"); leadType != "" {
		input.LeadType = &leadType
	}
	if fromStr := r.URL.Query().Get("from"); fromStr != "" {
		if t, err := time.Parse(time.RFC3339, fromStr); err == nil {
			input.From = &t
		} else if t, err := time.Parse("2006-01-02", fromStr); err == nil {
			input.From = &t
		}
	}
	if toStr := r.URL.Query().Get("to"); toStr != "" {
		if t, err := time.Parse(time.RFC3339, toStr); err == nil {
			input.To = &t
		} else if t, err := time.Parse("2006-01-02", toStr); err == nil {
			eod := t.Add(24*time.Hour - time.Nanosecond)
			input.To = &eod
		}
	}

	// CSV streams below and stays the default; PDF and Excel go through the shared reports module.
	if f := r.URL.Query().Get("format"); f != "" && f != "csv" {
		h.exportDocument(w, r, input, f)
		return
	}

	w.Header().Set("Content-Type", "text/csv")
	w.Header().Set("Content-Disposition", "attachment; filename=leads.csv")
	// Exports hand personal data to a file, so record who took one and with which filters.
	audit.Tenant(r.Context(), h.service.client, h.logger, tenantID, "lead.exported", "lead", nil, map[string]any{"filters": r.URL.RawQuery})
	w.WriteHeader(http.StatusOK)

	writer := csv.NewWriter(w)
	_ = writer.Write([]string{
		"email", "phone", "first_name", "last_name", "source", "lead_type",
		"utm_source", "utm_medium", "utm_campaign", "interest", "created_at",
	})

	// Rows stream page by page; the status line is already sent, so a failure
	// mid-way is logged and the file simply ends early.
	rows := 0
	err = h.service.ExportEach(r.Context(), input, func(l *ent.Lead) error {
		rows++
		if err := writer.Write([]string{
			derefStr(l.Email),
			derefStr(l.Phone),
			derefStr(l.FirstName),
			derefStr(l.LastName),
			l.Source,
			l.LeadType,
			derefStr(l.UtmSource),
			derefStr(l.UtmMedium),
			derefStr(l.UtmCampaign),
			derefStr(l.Interest),
			l.CreatedAt.Format(time.RFC3339),
		}); err != nil {
			return err
		}
		if rows%exportFlushEvery == 0 {
			writer.Flush()
		}
		return nil
	})
	writer.Flush()
	if err != nil {
		h.logger.Error("lead export stopped early", zap.Int("rows", rows), zap.Error(err))
	}
}

// exportFlushEvery sends the CSV to the client in chunks while it is built.
const exportFlushEvery = 500

// ingestFromServiceRequest is the body accepted by POST /api/v1/internal/leads.
// Called by Codevertex platform services (codevertex-website, ordering-backend, etc.)
// to push leads into MarketFlow via the shared INTERNAL_SERVICE_KEY.
type ingestFromServiceRequest struct {
	ServiceOrigin string `json:"service_origin"` // e.g. "codevertex-website", "maskani-api"
	// Source is the lead source to record ("website_contact", "property_enquiry"); default
	// platform_service.
	Source      string         `json:"source"`
	Email       *string        `json:"email"`
	Phone       *string        `json:"phone"`
	FirstName   *string        `json:"first_name"`
	LastName    *string        `json:"last_name"`
	LeadType    string         `json:"lead_type"` // customer | recruit
	Interest    *string        `json:"interest"`
	UTMSource   *string        `json:"utm_source"`
	UTMMedium   *string        `json:"utm_medium"`
	UTMCampaign *string        `json:"utm_campaign"`
	Metadata    map[string]any `json:"metadata"`
	// RequireContact is set by a caller relaying a sign-up a person filled in (the assistant's
	// book_meeting): email AND phone are then required (400 missing_phone, invalid_email...).
	RequireContact bool `json:"require_contact"`
}

// IngestFromService handles POST /api/v1/internal/leads.
// Authenticated by X-API-Key (INTERNAL_SERVICE_KEY); no JWT required. X-Tenant-ID is the tenant's
// UUID or slug. A person the tenant already has (same email or last 9 phone digits) is not a new
// lead: the submission goes on their lead and the answer is 200 with "created": false; a new
// person is 201 with "created": true.
// @Summary Push a lead from another service
// @Tags Internal
// @Accept json
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID or slug"
// @Param request body ingestFromServiceRequest true "Lead"
// @Success 201 {object} map[string]interface{}
// @Success 200 {object} map[string]interface{}
// @Router /internal/leads [post]
func (h *Handler) IngestFromService(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.tenantOr400(w, r)
	if !ok {
		return
	}

	var req ingestFromServiceRequest
	if err := httpapi.DecodeJSON(r, &req); err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_body", "invalid request body", nil)
		return
	}

	if req.RequireContact {
		if cerr := CheckContact(req.Email, req.Phone); cerr != nil {
			httpapi.Error(w, http.StatusBadRequest, cerr.Code, cerr.Message, nil)
			return
		}
	} else if blank(req.Email) && blank(req.Phone) {
		httpapi.Error(w, http.StatusBadRequest, "missing_contact", "at least one of email or phone is required", nil)
		return
	}
	if req.ServiceOrigin == "" {
		req.ServiceOrigin = "unknown"
	}

	// Merge service_origin into metadata so it's queryable from the CRM.
	meta := map[string]any{}
	for k, v := range req.Metadata {
		meta[k] = v
	}
	meta["service_origin"] = req.ServiceOrigin

	in := CreateInput{
		TenantID:    tenantID,
		Email:       trimPtr(req.Email),
		Phone:       trimPtr(req.Phone),
		FirstName:   trimPtr(req.FirstName),
		LastName:    trimPtr(req.LastName),
		Source:      orDefault(req.Source, "platform_service"),
		UTMSource:   req.UTMSource,
		UTMMedium:   req.UTMMedium,
		UTMCampaign: req.UTMCampaign,
		LeadType:    orDefault(req.LeadType, "customer"),
		Interest:    trimPtr(req.Interest),
		Metadata:    meta,

		RequireContact: req.RequireContact,
	}
	// Attachment, job and service-pitch enquiries are not leads (owner, 2026-11-24).
	filter := PlatformLeadFilter()
	if t, err := h.service.client.Tenant.Get(r.Context(), tenantID); err == nil {
		filter = filter.WithTenant(t.Metadata)
	}
	if kind := filter.NonLeadKind(in); kind != "" {
		httpapi.JSON(w, http.StatusOK, map[string]any{"lead": nil, "created": false, "not_a_lead": kind})
		return
	}
	res, err := h.service.Capture(r.Context(), in)
	var limitErr *LimitError
	if errors.As(err, &limitErr) {
		httpapi.JSON(w, http.StatusPaymentRequired, limitErr.Body())
		return
	}
	if err != nil {
		h.logger.Error("failed to ingest service lead", zap.Error(err))
		httpapi.Error(w, http.StatusInternalServerError, "ingest_failed", "failed to create lead", nil)
		return
	}
	status := http.StatusOK
	if res.Created {
		status = http.StatusCreated
	}
	out := map[string]any{"lead": res.Lead, "created": res.Created, "submission_id": nilIfZero(res.ActivityID)}
	// A known customer: lead is their existing one or null (marketflow-ai's book_meeting then books
	// without a lead id, and the meeting links to the contact by the attendee's email).
	if res.Match.IsCustomer {
		out["contact_id"] = res.Match.ContactID
		out[contacts.MetaExistingCustomer] = true
	}
	httpapi.JSON(w, status, out)
}

func nilIfZero(id uuid.UUID) any {
	if id == uuid.Nil {
		return nil
	}
	return id
}

// derefStr safely dereferences a string pointer.
func derefStr(s *string) string {
	if s != nil {
		return *s
	}
	return ""
}

// extractTenantID extracts tenant ID from X-Tenant-ID header.
func extractTenantID(r *http.Request) (uuid.UUID, error) {
	header := r.Header.Get("X-Tenant-ID")
	if header == "" {
		return uuid.UUID{}, fmt.Errorf("X-Tenant-ID header is required")
	}
	return uuid.Parse(header)
}

