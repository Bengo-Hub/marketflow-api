package contacts

import (
	"fmt"
	"net/http"
	"strings"
	"time"

	hwcontact "github.com/Bengo-Hub/httpware/contact"
	"github.com/Bengo-Hub/pagination"
	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/httpapi"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"
)

// Handler handles HTTP requests for contacts.
type Handler struct {
	service    *Service
	logger     *zap.Logger
	view360Cfg View360Config
	// segmentFilter narrows the S2S reach list to a segment (segments' rule engine).
	segmentFilter SegmentFilter
	// reachDecorator narrows or enriches the reach list for queries it owns (reach_decorator.go).
	reachDecorator ReachDecorator
}

// NewHandler creates a new contact handler.
func NewHandler(service *Service, logger *zap.Logger, opts ...func(*Handler)) *Handler {
	h := &Handler{
		service: service,
		logger:  logger.Named("contacts.handler"),
	}
	for _, o := range opts {
		o(h)
	}
	return h
}

// WithView360Config sets the cross-service URL config for the 360° view.
func WithView360Config(cfg View360Config) func(*Handler) {
	return func(h *Handler) { h.view360Cfg = cfg }
}

// validContactTypes is every contact_type value written anywhere in the fleet: the four the UI
// offers, plus platform_tenant which the subscription consumer writes for platform customers.
var validContactTypes = map[string]bool{
	"customer":        true,
	"prospect":        true,
	"recruit":         true,
	"downline":        true,
	"platform_tenant": true,
}

// trimmedOrNil returns the trimmed value, or nil when it is nil or blank.
func trimmedOrNil(s *string) *string {
	if s == nil {
		return nil
	}
	t := strings.TrimSpace(*s)
	if t == "" {
		return nil
	}
	return &t
}

type createContactRequest struct {
	Email            *string        `json:"email"`
	Phone            *string        `json:"phone"`
	FirstName        *string        `json:"first_name"`
	LastName         *string        `json:"last_name"`
	ContactType      string         `json:"contact_type"`
	LeadID           *uuid.UUID     `json:"lead_id"`
	FLPCustomerID    *string        `json:"flp_customer_id"`
	ProductInterests []string       `json:"product_interests"`
	Metadata         map[string]any `json:"metadata"`
	// Birthday is {"month","day","year"?} or a "DD/MM", "DD/MM/YYYY", "YYYY-MM-DD" or "MM-DD" string.
	Birthday BirthdayField `json:"birthday" swaggertype:"object"`
}

type updateContactRequest struct {
	Email            *string        `json:"email"`
	Phone            *string        `json:"phone"`
	FirstName        *string        `json:"first_name"`
	LastName         *string        `json:"last_name"`
	ContactType      *string        `json:"contact_type"`
	FLPCustomerID    *string        `json:"flp_customer_id"`
	TotalCC          *float64       `json:"total_cc"`
	TotalOrders      *int           `json:"total_orders"`
	ProductInterests []string       `json:"product_interests"`
	SubscribedEmail  *bool          `json:"subscribed_email"`
	SubscribedSMS    *bool          `json:"subscribed_sms"`
	Metadata         map[string]any `json:"metadata"`
	// OptedOut says the person asked for no messages at all: no offers and no greetings.
	OptedOut bool `json:"opted_out"`
	// Birthday as on create; null or "" removes it, leaving the key out keeps it.
	Birthday BirthdayField `json:"birthday" swaggertype:"object"`
}

// birthdayUpdate turns a request's birthday key into the update fields.
func birthdayUpdate(f BirthdayField) (b *Birthday, clear bool) {
	if !f.Present {
		return nil, false
	}
	return f.Value, f.Value == nil
}

// badBirthday answers 400 invalid_birthday when the request's birthday did not parse.
func badBirthday(w http.ResponseWriter, f BirthdayField) bool {
	if f.Err == nil {
		return false
	}
	httpapi.Error(w, http.StatusBadRequest, "invalid_birthday", f.Err.Error(), nil)
	return true
}

// Create handles POST /api/v1/contacts
// @Summary Create a contact
// @Description Creates a contact with auto-deduplication by email/phone
// @Tags Contacts
// @Accept json
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param request body createContactRequest true "Contact data"
// @Success 201 {object} map[string]interface{}
// @Security bearerAuth
// @Router /contacts [post]
func (h *Handler) Create(w http.ResponseWriter, r *http.Request) {
	tenantID, err := extractTenantID(r)
	if err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_tenant", "missing or invalid X-Tenant-ID header", nil)
		return
	}

	var req createContactRequest
	if err := httpapi.DecodeJSON(r, &req); err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_body", "invalid request body", nil)
		return
	}

	if req.ContactType == "" {
		req.ContactType = "customer"
	}
	if !validContactTypes[req.ContactType] {
		httpapi.Error(w, http.StatusBadRequest, "invalid_contact_type", "contact_type is not one of the allowed types", nil)
		return
	}

	// A blank value counts as absent. A contact with neither phone nor email cannot be
	// deduplicated, so it is refused here (the social inbox and tenant syncer create through
	// the service directly and are not affected).
	req.Email = trimmedOrNil(req.Email)
	req.Phone = trimmedOrNil(req.Phone)
	if req.Email == nil && req.Phone == nil {
		httpapi.Error(w, http.StatusBadRequest, "missing_identifier", "at least one of phone or email is required", nil)
		return
	}
	if req.Phone != nil && !hwcontact.ValidPhone(*req.Phone, hwcontact.DefaultRegion) {
		httpapi.Error(w, http.StatusBadRequest, "invalid_phone", "phone is not a valid phone number", nil)
		return
	}
	if req.Email != nil && !hwcontact.ValidEmailSyntax(*req.Email) {
		httpapi.Error(w, http.StatusBadRequest, "invalid_email", "email is not a valid email address", nil)
		return
	}
	if badBirthday(w, req.Birthday) {
		return
	}

	result, err := h.service.Create(r.Context(), CreateInput{
		TenantID:         tenantID,
		Email:            req.Email,
		Phone:            req.Phone,
		FirstName:        req.FirstName,
		LastName:         req.LastName,
		ContactType:      req.ContactType,
		LeadID:           req.LeadID,
		FLPCustomerID:    req.FLPCustomerID,
		ProductInterests: req.ProductInterests,
		Metadata:         req.Metadata,
		Birthday:         req.Birthday.Value,
	})
	if err != nil {
		h.logger.Error("failed to create contact", zap.Error(err))
		httpapi.Error(w, http.StatusInternalServerError, "create_failed", "failed to create contact", nil)
		return
	}

	httpapi.JSON(w, http.StatusCreated, contactView(result, h.defaultOn(r, tenantID)))
}

// List handles GET /api/v1/contacts
// @Summary List contacts
// @Tags Contacts
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param contact_type query string false "Filter: customer, prospect, recruit, downline"
// @Param limit query int false "Page size"
// @Param offset query int false "Offset"
// @Success 200 {object} map[string]interface{}
// @Security bearerAuth
// @Router /contacts [get]
func (h *Handler) List(w http.ResponseWriter, r *http.Request) {
	tenantID, err := extractTenantID(r)
	if err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_tenant", "missing or invalid X-Tenant-ID header", nil)
		return
	}

	contactType := r.URL.Query().Get("contact_type")
	q := r.URL.Query().Get("q")
	p := pagination.Parse(r)
	input := ListInput{
		TenantID: tenantID,
		Limit:    p.Limit,
		Offset:   p.Offset,
	}
	if contactType != "" {
		input.ContactType = &contactType
	}
	if q != "" {
		input.Query = &q
	}

	results, total, err := h.service.List(r.Context(), input)
	if err != nil {
		h.logger.Error("failed to list contacts", zap.Error(err))
		httpapi.Error(w, http.StatusInternalServerError, "list_failed", "failed to list contacts", nil)
		return
	}
	h.service.ReadThrough(r.Context(), results...)

	httpapi.JSON(w, http.StatusOK, pagination.NewResponse(contactViews(results, h.defaultOn(r, tenantID)), total, p))
}

// Get handles GET /api/v1/contacts/{id}
// @Summary Get a contact by ID
// @Tags Contacts
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param id path string true "Contact UUID"
// @Success 200 {object} map[string]interface{}
// @Security bearerAuth
// @Router /contacts/{id} [get]
func (h *Handler) Get(w http.ResponseWriter, r *http.Request) {
	tenantID, err := extractTenantID(r)
	if err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_tenant", "missing or invalid X-Tenant-ID header", nil)
		return
	}

	contactID, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_id", "invalid contact ID", nil)
		return
	}

	result, err := h.service.Get(r.Context(), tenantID, contactID)
	if err != nil {
		httpapi.Error(w, http.StatusNotFound, "not_found", "contact not found", nil)
		return
	}
	h.service.ReadThrough(r.Context(), result)

	httpapi.JSON(w, http.StatusOK, contactView(result, h.defaultOn(r, tenantID)))
}

// Update handles PUT /api/v1/contacts/{id}
// @Summary Update a contact
// @Tags Contacts
// @Accept json
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param id path string true "Contact UUID"
// @Param request body updateContactRequest true "Fields to update"
// @Success 200 {object} map[string]interface{}
// @Security bearerAuth
// @Router /contacts/{id} [put]
func (h *Handler) Update(w http.ResponseWriter, r *http.Request) {
	tenantID, err := extractTenantID(r)
	if err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_tenant", "missing or invalid X-Tenant-ID header", nil)
		return
	}

	contactID, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_id", "invalid contact ID", nil)
		return
	}

	var req updateContactRequest
	if err := httpapi.DecodeJSON(r, &req); err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_body", "invalid request body", nil)
		return
	}
	if badBirthday(w, req.Birthday) {
		return
	}
	bday, clearBday := birthdayUpdate(req.Birthday)
	if req.OptedOut {
		// The person asked for no messages at all: both switches go off, whatever the form shows.
		off := false
		req.SubscribedEmail, req.SubscribedSMS = &off, &off
	}

	result, err := h.service.Update(r.Context(), tenantID, contactID, UpdateInput{
		Email:            req.Email,
		Phone:            req.Phone,
		FirstName:        req.FirstName,
		LastName:         req.LastName,
		ContactType:      req.ContactType,
		FLPCustomerID:    req.FLPCustomerID,
		TotalCC:          req.TotalCC,
		TotalOrders:      req.TotalOrders,
		ProductInterests: req.ProductInterests,
		SubscribedEmail:  req.SubscribedEmail,
		SubscribedSMS:    req.SubscribedSMS,
		OptedOut:         req.OptedOut,
		Metadata:         req.Metadata,
		Birthday:         bday,
		ClearBirthday:    clearBday,
	})
	if ent.IsNotFound(err) {
		// Final for the caller: a website that reports a guest's "no" stops trying here.
		httpapi.Error(w, http.StatusNotFound, "not_found", "contact not found", nil)
		return
	}
	if err != nil {
		h.logger.Error("failed to update contact", zap.Error(err))
		httpapi.Error(w, http.StatusInternalServerError, "update_failed", "failed to update contact", nil)
		return
	}

	httpapi.JSON(w, http.StatusOK, contactView(result, h.defaultOn(r, tenantID)))
}

// defaultOn is the business's marketing default (marketing.go).
func (h *Handler) defaultOn(r *http.Request, tenantID uuid.UUID) bool {
	return MarketingDefaultOn(r.Context(), h.service.client, tenantID)
}

type mergeContactsRequest struct {
	SurvivorID   uuid.UUID   `json:"survivor_id"`
	DuplicateIDs []uuid.UUID `json:"duplicate_ids"`
}

// Merge handles POST /api/v1/contacts/merge — folds one or more duplicate contacts (created by
// the phone/email dedup gap that Create's normalization now closes going forward) into a single
// survivor. See Service.Merge for what actually moves.
// @Summary Merge duplicate contacts into one survivor
// @Tags Contacts
// @Accept json
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param body body mergeContactsRequest true "Survivor + duplicate contact IDs"
// @Success 200 {object} MergeResult
// @Security bearerAuth
// @Router /contacts/merge [post]
func (h *Handler) Merge(w http.ResponseWriter, r *http.Request) {
	tenantID, err := extractTenantID(r)
	if err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_tenant", "missing or invalid X-Tenant-ID header", nil)
		return
	}

	var req mergeContactsRequest
	if err := httpapi.DecodeJSON(r, &req); err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_body", "invalid request body", nil)
		return
	}
	if req.SurvivorID == uuid.Nil || len(req.DuplicateIDs) == 0 {
		httpapi.Error(w, http.StatusBadRequest, "invalid_request", "survivor_id and at least one duplicate_id are required", nil)
		return
	}

	result, err := h.service.Merge(r.Context(), tenantID, req.SurvivorID, req.DuplicateIDs)
	if err != nil {
		h.logger.Error("failed to merge contacts", zap.Error(err))
		httpapi.Error(w, http.StatusBadRequest, "merge_failed", err.Error(), nil)
		return
	}

	httpapi.JSON(w, http.StatusOK, result)
}

// Delete handles DELETE /api/v1/contacts/{id}
// @Summary Delete a contact
// @Tags Contacts
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param id path string true "Contact UUID"
// @Success 200 {object} map[string]string
// @Security bearerAuth
// @Router /contacts/{id} [delete]
func (h *Handler) Delete(w http.ResponseWriter, r *http.Request) {
	tenantID, err := extractTenantID(r)
	if err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_tenant", "missing or invalid X-Tenant-ID header", nil)
		return
	}

	contactID, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_id", "invalid contact ID", nil)
		return
	}

	if err := h.service.Delete(r.Context(), tenantID, contactID); err != nil {
		h.logger.Error("failed to delete contact", zap.Error(err))
		httpapi.Error(w, http.StatusInternalServerError, "delete_failed", "failed to delete contact", nil)
		return
	}

	httpapi.JSON(w, http.StatusOK, map[string]any{"status": "deleted"})
}

func extractTenantID(r *http.Request) (uuid.UUID, error) {
	header := r.Header.Get("X-Tenant-ID")
	if header == "" {
		return uuid.UUID{}, fmt.Errorf("X-Tenant-ID header is required")
	}
	return uuid.Parse(header)
}

// Get360 handles GET /api/v1/contacts/{id}/360
func (h *Handler) Get360(w http.ResponseWriter, r *http.Request) {
	tenantID, err := extractTenantID(r)
	if err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_tenant", "missing or invalid X-Tenant-ID header", nil)
		return
	}

	contactID, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_id", "invalid contact ID", nil)
		return
	}

	result, err := h.service.Get360(r.Context(), tenantID, contactID, h.view360Cfg)
	if err != nil {
		h.logger.Error("failed to get 360 view", zap.Error(err))
		httpapi.Error(w, http.StatusNotFound, "not_found", "contact not found", nil)
		return
	}
	h.service.ReadThrough(r.Context(), result.Contact)

	httpapi.JSON(w, http.StatusOK, result)
}

// GetByEmail handles GET /api/v1/internal/contacts/by-email?email=&tenant_id=
// S2S only — requires X-API-Key, no JWT.
func (h *Handler) GetByEmail(w http.ResponseWriter, r *http.Request) {
	email := r.URL.Query().Get("email")
	if email == "" {
		httpapi.Error(w, http.StatusBadRequest, "missing_email", "email query parameter required", nil)
		return
	}

	tenantIDStr := r.URL.Query().Get("tenant_id")
	tenantID, err := uuid.Parse(tenantIDStr)
	if err != nil {
		httpapi.Error(w, http.StatusBadRequest, "missing_tenant", "tenant_id query parameter required", nil)
		return
	}

	c, err := h.service.ByEmail(r.Context(), tenantID, email)
	if err != nil {
		httpapi.Error(w, http.StatusNotFound, "not_found", "contact not found", nil)
		return
	}

	// Return minimal profile only — never the full contact to S2S callers
	httpapi.JSON(w, http.StatusOK, map[string]any{
		"id":         c.ID,
		"first_name": c.FirstName,
		"last_name":  c.LastName,
		"email":      c.Email,
		"phone":      c.Phone,
	})
}

// UpsertByPhone handles POST /api/v1/internal/contacts/upsert.
// S2S only — creates or returns an existing contact by phone and/or email.
// Requires X-API-Key, no JWT. At least one of phone or email must be provided.
// Deduplication checks email first, then phone, so a customer returning with a
// different payment method but the same email or phone is never duplicated.
func (h *Handler) UpsertByPhone(w http.ResponseWriter, r *http.Request) {
	var req struct {
		TenantID  string `json:"tenant_id"`
		Phone     string `json:"phone"`
		Email     string `json:"email"`
		FirstName string `json:"first_name"`
		LastName  string `json:"last_name"`
		// Source names the calling system (e.g. "hadia"); kept in metadata.source only when the
		// contact has none, so an earlier origin is never overwritten (7 December 2026).
		Source string `json:"source"`
		// Metadata is merged into the contact's metadata, the caller's own ids such as
		// hadia_owner_id. Short string values only; see upsertMeta.
		Metadata map[string]any `json:"metadata"`
		// The person's marketing choice as the calling service recorded it (Hadia's "news and
		// offers" consent). Sent only by a service that holds a consent record; needs source.
		// Turning one on records consent_source "<source>_consent" and consent_at; off clears it.
		SubscribedEmail *bool  `json:"subscribed_email"`
		SubscribedSMS   *bool  `json:"subscribed_sms"`
		ConsentAt       string `json:"consent_at"` // RFC 3339, when the person agreed; default now
		// ExplicitOptIn says the person ticked a marketing box just now. Without it a channel the
		// person opted out of stays off: consent that comes with accepting terms (an order's
		// "By placing this order you agree...") never re-subscribes them. See keepOptOuts.
		ExplicitOptIn bool `json:"explicit_opt_in"`
		// OptedOut says the person turned marketing off in the calling service: both channels go
		// off and the opt-out is recorded, so greetings by default never reach them again either.
		OptedOut bool `json:"opted_out"`
		// FillMissing says the service checked these details itself (a verified sign-in): they are
		// added to an existing contact where it has none, or only a placeholder email.
		FillMissing bool `json:"fill_missing"`
		// Birthday as on POST /contacts. It fills an existing contact's birthday only when it has
		// none; it never replaces one.
		Birthday BirthdayField `json:"birthday"`
	}
	if err := httpapi.DecodeJSON(r, &req); err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_body", "invalid request body", nil)
		return
	}
	if req.Phone == "" && req.Email == "" {
		httpapi.Error(w, http.StatusBadRequest, "missing_identifier", "at least one of phone or email is required", nil)
		return
	}
	if badBirthday(w, req.Birthday) {
		return
	}
	patch, perr := upsertMeta(req.Source, req.Metadata)
	if perr != "" {
		httpapi.Error(w, http.StatusBadRequest, "invalid_metadata", perr, nil)
		return
	}
	if req.OptedOut {
		off := false
		req.SubscribedEmail, req.SubscribedSMS, req.ExplicitOptIn = &off, &off, false
	}
	consenting := req.SubscribedEmail != nil || req.SubscribedSMS != nil
	if consenting && req.Source == "" {
		httpapi.Error(w, http.StatusBadRequest, "missing_source", "source is required with a marketing choice", nil)
		return
	}
	consentAt := time.Now().UTC()
	if req.ConsentAt != "" {
		t, terr := time.Parse(time.RFC3339, req.ConsentAt)
		if terr != nil || t.After(consentAt.Add(5*time.Minute)) {
			httpapi.Error(w, http.StatusBadRequest, "invalid_consent_at", "consent_at must be an RFC 3339 time, not in the future", nil)
			return
		}
		consentAt = t.UTC()
	}
	tenantID, err := uuid.Parse(req.TenantID)
	if err != nil {
		httpapi.Error(w, http.StatusBadRequest, "missing_tenant", "valid tenant_id is required", nil)
		return
	}
	var firstName *string
	if req.FirstName != "" {
		firstName = &req.FirstName
	}
	var lastName *string
	if req.LastName != "" {
		lastName = &req.LastName
	}
	inp := CreateInput{
		TenantID:    tenantID,
		FirstName:   firstName,
		LastName:    lastName,
		ContactType: "customer",
		Birthday:    req.Birthday.Value,
	}
	if req.Phone != "" {
		inp.Phone = &req.Phone
	}
	if req.Email != "" {
		inp.Email = &req.Email
	}
	if len(patch) > 0 {
		inp.Metadata = patch
	}
	c, err := h.service.Create(r.Context(), inp)
	if err != nil {
		h.logger.Error("upsert contact failed", zap.Error(err))
		httpapi.Error(w, http.StatusInternalServerError, "upsert_failed", "failed to upsert contact", nil)
		return
	}
	if req.FillMissing {
		if fill, ok := missingDetails(c, req.Email, req.Phone, firstName, lastName); ok {
			// On its own, so a detail another contact already holds never blocks the consent below.
			if filled, ferr := h.service.Update(r.Context(), tenantID, c.ID, fill); ferr != nil {
				h.logger.Warn("upsert contact: missing details not filled", zap.String("contact_id", c.ID.String()), zap.Error(ferr))
			} else {
				c = filled
			}
		}
	}
	// An existing contact keeps its fields; only the caller's metadata keys it lacks or that
	// changed are added (source never replaces an earlier one).
	merged, changed := mergeUpsertMeta(c.Metadata, patch)
	up := UpdateInput{}
	if consenting && !req.ExplicitOptIn {
		req.SubscribedEmail, req.SubscribedSMS = keepOptOuts(c, req.SubscribedEmail, req.SubscribedSMS)
		consenting = req.SubscribedEmail != nil || req.SubscribedSMS != nil
	}
	if consenting {
		var consentChanged bool
		merged, consentChanged = applyServiceConsent(merged, c.SubscribedEmail, c.SubscribedSms, req.SubscribedEmail, req.SubscribedSMS, req.Source, consentAt)
		if consentChanged {
			changed = true
			up.SubscribedEmail, up.SubscribedSMS = req.SubscribedEmail, req.SubscribedSMS
		}
	}
	if req.OptedOut {
		up.SubscribedEmail, up.SubscribedSMS, up.OptedOut = req.SubscribedEmail, req.SubscribedSMS, true
		changed = changed || len(newlyOff(c, up, h.defaultOn(r, tenantID))) > 0
	}
	if changed {
		up.Metadata = merged
	}
	if req.Birthday.Value != nil && c.BirthMonth == nil {
		up.Birthday = req.Birthday.Value
		changed = true
	}
	if changed {
		if updated, uerr := h.service.Update(r.Context(), tenantID, c.ID, up); uerr != nil {
			h.logger.Warn("upsert contact: update of an existing contact failed", zap.String("contact_id", c.ID.String()), zap.Error(uerr))
		} else {
			c = updated
		}
	}
	httpapi.JSON(w, http.StatusOK, identityView(c))
}

// UpdateInternal handles PUT /api/v1/internal/contacts/{id} — S2S only (requires X-API-Key, no
// JWT). Lets an owning service (treasury-api's Clients page, pos-api's Customers page) edit a
// contact's identity fields on the customer's behalf — no service has its own local copy of
// name/email/phone (the CRM is the single source of truth), so an "edit customer" action anywhere
// on the platform must land here. Same field set/semantics as the tenant-facing Update; the only
// difference is how the caller authenticates and supplies tenant_id (body, not JWT/header).
func (h *Handler) UpdateInternal(w http.ResponseWriter, r *http.Request) {
	contactID, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_id", "invalid contact ID", nil)
		return
	}
	var req struct {
		TenantID string `json:"tenant_id"`
		updateContactRequest
	}
	if err := httpapi.DecodeJSON(r, &req); err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_body", "invalid request body", nil)
		return
	}
	tenantID, err := uuid.Parse(req.TenantID)
	if err != nil {
		httpapi.Error(w, http.StatusBadRequest, "missing_tenant", "valid tenant_id is required", nil)
		return
	}
	if badBirthday(w, req.Birthday) {
		return
	}
	bday, clearBday := birthdayUpdate(req.Birthday)
	in := UpdateInput{
		Email: req.Email, Phone: req.Phone, FirstName: req.FirstName, LastName: req.LastName,
		ContactType: req.ContactType, Metadata: req.Metadata,
		Birthday: bday, ClearBirthday: clearBday,
	}
	if req.OptedOut {
		// A person's "no" counts whichever service hands it on. It was read here and dropped.
		off := false
		in.OptedOut, in.SubscribedEmail, in.SubscribedSMS = true, &off, &off
	}

	result, err := h.service.Update(r.Context(), tenantID, contactID, in)
	if ent.IsNotFound(err) {
		httpapi.Error(w, http.StatusNotFound, "not_found", "contact not found", nil)
		return
	}
	if err != nil {
		h.logger.Error("internal update contact failed", zap.Error(err))
		httpapi.Error(w, http.StatusBadRequest, "update_failed", err.Error(), nil)
		return
	}
	httpapi.JSON(w, http.StatusOK, contactView(result, h.defaultOn(r, tenantID)))
}

// DeleteInternal handles DELETE /api/v1/internal/contacts/{id}?tenant_id= — S2S only (requires
// X-API-Key, no JWT). See Service.Delete's own doc comment for what this does and does not
// cascade — callers (treasury-api's customer-delete orchestration) are responsible for verifying
// it's safe to delete (e.g. zero AR balance) BEFORE calling this; the CRM itself has no visibility
// into another service's financial state to check that on its own.
func (h *Handler) DeleteInternal(w http.ResponseWriter, r *http.Request) {
	contactID, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_id", "invalid contact ID", nil)
		return
	}
	tenantID, err := uuid.Parse(r.URL.Query().Get("tenant_id"))
	if err != nil {
		httpapi.Error(w, http.StatusBadRequest, "missing_tenant", "tenant_id query parameter required", nil)
		return
	}
	if err := h.service.Delete(r.Context(), tenantID, contactID); err != nil {
		h.logger.Error("internal delete contact failed", zap.Error(err))
		httpapi.Error(w, http.StatusInternalServerError, "delete_failed", "failed to delete contact", nil)
		return
	}
	httpapi.JSON(w, http.StatusOK, map[string]any{"status": "deleted"})
}

// maxBatchContacts is the most ids one InternalBatch call may ask for.
const maxBatchContacts = 200

// identityView is the minimal profile S2S callers get, never the full contact.
func identityView(c *ent.Contact) map[string]any {
	return map[string]any{
		"id":         c.ID,
		"first_name": c.FirstName,
		"last_name":  c.LastName,
		"email":      c.Email,
		"phone":      c.Phone,
		"birthday":   birthdayView(c),
	}
}

// InternalGet handles GET /api/v1/internal/contacts/{id}?tenant_id=
// S2S only, requires X-API-Key. A contact of another tenant answers 404.
func (h *Handler) InternalGet(w http.ResponseWriter, r *http.Request) {
	contactID, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_id", "invalid contact ID", nil)
		return
	}
	tenantID, err := uuid.Parse(r.URL.Query().Get("tenant_id"))
	if err != nil {
		httpapi.Error(w, http.StatusBadRequest, "missing_tenant", "tenant_id query parameter required", nil)
		return
	}
	c, err := h.service.Get(r.Context(), tenantID, contactID)
	if err != nil {
		httpapi.Error(w, http.StatusNotFound, "not_found", "contact not found", nil)
		return
	}
	h.service.ReadThrough(r.Context(), c)
	httpapi.JSON(w, http.StatusOK, identityView(c))
}

// InternalBatch handles POST /api/v1/internal/contacts/batch with {tenant_id, ids}.
// S2S only, requires X-API-Key. Ids that are missing or belong to another tenant are omitted.
func (h *Handler) InternalBatch(w http.ResponseWriter, r *http.Request) {
	var req struct {
		TenantID string      `json:"tenant_id"`
		IDs      []uuid.UUID `json:"ids"`
	}
	if err := httpapi.DecodeJSON(r, &req); err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_body", "invalid request body", nil)
		return
	}
	tenantID, err := uuid.Parse(req.TenantID)
	if err != nil {
		httpapi.Error(w, http.StatusBadRequest, "missing_tenant", "valid tenant_id is required", nil)
		return
	}
	if len(req.IDs) > maxBatchContacts {
		httpapi.Error(w, http.StatusBadRequest, "too_many_ids", "at most 200 ids per request", nil)
		return
	}
	rows, err := h.service.GetMany(r.Context(), tenantID, req.IDs)
	if err != nil {
		h.logger.Error("internal batch get contacts failed", zap.Error(err))
		httpapi.Error(w, http.StatusInternalServerError, "batch_failed", "failed to load contacts", nil)
		return
	}
	h.service.ReadThrough(r.Context(), rows...)
	data := make([]map[string]any, 0, len(rows))
	for _, c := range rows {
		data = append(data, identityView(c))
	}
	httpapi.JSON(w, http.StatusOK, map[string]any{"data": data})
}

// GetByPhone handles GET /api/v1/internal/contacts/by-phone?phone=&tenant_id=
// S2S only — requires X-API-Key, no JWT.
func (h *Handler) GetByPhone(w http.ResponseWriter, r *http.Request) {
	phone := r.URL.Query().Get("phone")
	if phone == "" {
		httpapi.Error(w, http.StatusBadRequest, "missing_phone", "phone query parameter required", nil)
		return
	}

	tenantIDStr := r.URL.Query().Get("tenant_id")
	tenantID, err := uuid.Parse(tenantIDStr)
	if err != nil {
		httpapi.Error(w, http.StatusBadRequest, "missing_tenant", "tenant_id query parameter required", nil)
		return
	}

	c, err := h.service.ByPhone(r.Context(), tenantID, phone)
	if err != nil {
		httpapi.Error(w, http.StatusNotFound, "not_found", "contact not found", nil)
		return
	}

	httpapi.JSON(w, http.StatusOK, map[string]any{
		"id":         c.ID,
		"first_name": c.FirstName,
		"last_name":  c.LastName,
		"email":      c.Email,
		"phone":      c.Phone,
	})
}
