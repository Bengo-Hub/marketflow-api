package meetings

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/Bengo-Hub/pagination"
	authclient "github.com/Bengo-Hub/shared-auth-client"
	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/httpapi"
	"github.com/bengobox/marketflow-api/internal/modules/contacts"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"
)

// Handler handles HTTP requests for scheduled meetings.
type Handler struct {
	service *Service
	logger  *zap.Logger
	// guard checks invites a service key books for a visitor (marketflow-ai's book_meeting tool);
	// nil leaves them unchecked (booking_guard.go).
	guard *BookingGuard
	// availability checks a booking made for one of the business's reasons against its hours,
	// meetings, calendar and gap (the AI's book_meeting, owner 2026-11-29); nil skips the check.
	availability *Availability
	// qualify moves a visitor's lead to qualified once they book (the booking page does the same);
	// nil skips it.
	qualify LeadQualifier
}

// LeadQualifier marks a lead qualified after its visitor booked a meeting.
type LeadQualifier func(ctx context.Context, tenantID, leadID uuid.UUID) error

// WithLeadQualifier qualifies the lead of a meeting a service key books for a visitor (the AI's
// book_meeting), so an assistant booking matches a booking made on the booking page.
func (h *Handler) WithLeadQualifier(q LeadQualifier) *Handler {
	h.qualify = q
	return h
}

// WithAvailability makes bookings with a reason, and GET /meetings/availability, use the
// business's booking settings.
func (h *Handler) WithAvailability(a *Availability) *Handler {
	h.availability = a
	return h
}

// Availability handles GET /api/v1/meetings/availability?date=YYYY-MM-DD&reason=: the business's
// booking reasons and the free slots that day for the reason (the AI's check_availability tool).
// @Summary Free booking slots
// @Tags Meetings
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param date query string true "YYYY-MM-DD in the business's time zone"
// @Param reason query string false "Booking reason key"
// @Success 200 {object} map[string]interface{}
// @Security bearerAuth
// @Router /meetings/availability [get]
func (h *Handler) Availability(w http.ResponseWriter, r *http.Request) {
	tenantID, err := extractTenantID(r)
	if err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_tenant", "missing or invalid X-Tenant-ID header", nil)
		return
	}
	if h.availability == nil {
		httpapi.Error(w, http.StatusServiceUnavailable, "unavailable", "booking is not available", nil)
		return
	}
	date := r.URL.Query().Get("date")
	plan, err := h.availability.Plan(r.Context(), tenantID, date, date, r.URL.Query().Get("reason"))
	if errors.Is(err, ErrInvalidBookingSettings) {
		httpapi.Error(w, http.StatusBadRequest, "invalid_request", err.Error(), nil)
		return
	}
	if err != nil {
		h.logger.Warn("availability", zap.Error(err))
		httpapi.Error(w, http.StatusServiceUnavailable, "availability_failed", "could not check the calendar; try again shortly", nil)
		return
	}
	slots := make([]string, 0, len(plan.Slots[date]))
	for _, s := range plan.Slots[date] {
		slots = append(slots, s.Start.UTC().Format(time.RFC3339))
	}
	reasons := make([]map[string]any, 0, len(plan.Settings.Reasons))
	for _, rs := range plan.Settings.Reasons {
		reasons = append(reasons, map[string]any{"key": rs.Key, "label": rs.Label, "description": rs.Description,
			"duration_minutes": plan.Settings.MinutesFor(rs)})
	}
	httpapi.JSON(w, http.StatusOK, map[string]any{"date": date, "timezone": plan.Location.String(),
		"reason": plan.Reason.Key, "slots": slots, "reasons": reasons})
}

// WithBookingGuard checks the invites a service key books (the AI's book_meeting tool): the
// address, and the per-tenant and per-address daily caps. The per-visitor-address cap does not
// apply there, since the call comes from marketflow-ai, not from the visitor.
func (h *Handler) WithBookingGuard(g *BookingGuard) *Handler {
	h.guard = g
	return h
}

// NewHandler creates a new scheduled meeting handler.
func NewHandler(service *Service, logger *zap.Logger) *Handler {
	return &Handler{
		service: service,
		logger:  logger.Named("meetings.handler"),
	}
}

type createMeetingRequest struct {
	LeadID            *uuid.UUID     `json:"lead_id"`
	ContactID         *uuid.UUID     `json:"contact_id"`
	ExternalBookingID *string        `json:"external_booking_id"`
	MeetingURL        *string        `json:"meeting_url"`
	ScheduledAt       time.Time      `json:"scheduled_at"`
	DurationMinutes   *int           `json:"duration_minutes"`
	MeetingType       *string        `json:"meeting_type"`
	Notes             *string        `json:"notes"`
	Metadata          map[string]any `json:"metadata"`
	AttendeeEmail     *string        `json:"attendee_email"`
	AttendeeName      *string        `json:"attendee_name"`
	OrganizerEmail    *string        `json:"organizer_email"`
	// Reason is one of the business's booking reasons (Settings > Booking). With it the time is
	// checked against the business's hours, meetings, calendar and gap, and the length, type and
	// invite title come from the reason.
	Reason *string `json:"reason"`
}

type updateMeetingRequest struct {
	LeadID            *uuid.UUID     `json:"lead_id"`
	ContactID         *uuid.UUID     `json:"contact_id"`
	ExternalBookingID *string        `json:"external_booking_id"`
	MeetingURL        *string        `json:"meeting_url"`
	ScheduledAt       *time.Time     `json:"scheduled_at"`
	DurationMinutes   *int           `json:"duration_minutes"`
	MeetingType       *string        `json:"meeting_type"`
	Status            *string        `json:"status"`
	Notes             *string        `json:"notes"`
	Metadata          map[string]any `json:"metadata"`
}

// Create handles POST /api/v1/meetings
// @Summary Create a new scheduled meeting
// @Description Creates a virtual meeting booking (public booking widget or manual)
// @Tags Meetings
// @Accept json
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param request body createMeetingRequest true "Meeting data"
// @Success 201 {object} map[string]interface{}
// @Failure 400 {object} httpapi.ErrorResponse
// @Failure 500 {object} httpapi.ErrorResponse
// @Security bearerAuth
// @Router /meetings [post]
func (h *Handler) Create(w http.ResponseWriter, r *http.Request) {
	tenantID, err := extractTenantID(r)
	if err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_tenant", "missing or invalid X-Tenant-ID header", nil)
		return
	}

	var req createMeetingRequest
	if err := httpapi.DecodeJSON(r, &req); err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_body", "invalid request body", nil)
		return
	}

	if req.ScheduledAt.IsZero() {
		httpapi.Error(w, http.StatusBadRequest, "invalid_body", "scheduled_at is required", nil)
		return
	}

	// A service key books for a visitor (the AI's book_meeting tool): the invite goes to an
	// outside address, so the address is checked, the daily caps apply, and the notes (written
	// from the visitor's words) stay on the meeting record, out of the calendar invite.
	c, _ := authclient.ClaimsFromContext(r.Context())
	visitor := c != nil && c.IsService && req.AttendeeEmail != nil
	if visitor {
		email, valid := NormalizeAttendeeEmail(*req.AttendeeEmail)
		if !valid {
			httpapi.Error(w, http.StatusBadRequest, "invalid_email", "attendee_email is not a valid email address", nil)
			return
		}
		req.AttendeeEmail = &email
		if err := h.guard.Allow(r.Context(), tenantID, email, ""); errors.Is(err, ErrBookingLimit) {
			httpapi.Error(w, http.StatusTooManyRequests, "booking_limit", err.Error(), nil)
			return
		}
		if req.MeetingType != nil {
			t := BookableMeetingType(*req.MeetingType)
			req.MeetingType = &t
		}
		if req.Notes != nil && strings.TrimSpace(*req.Notes) != "" {
			if req.Metadata == nil {
				req.Metadata = map[string]any{}
			}
			req.Metadata["booking_notes"] = *req.Notes
			req.Notes = nil
		}
		// A visitor the CRM already knows: the meeting links to their contact, and a customer's
		// meeting is marked so the team sees an existing customer booked (owner, 2026-12-02).
		if req.ContactID == nil {
			if m, err := contacts.MatchKnown(r.Context(), h.service.client, tenantID, email, ""); err != nil {
				h.logger.Warn("booking contact match", zap.Error(err))
			} else if m.Found() {
				id := m.ContactID
				req.ContactID = &id
				if md := m.Metadata(); md != nil {
					if req.Metadata == nil {
						req.Metadata = map[string]any{}
					}
					for k, v := range md {
						req.Metadata[k] = v
					}
				}
			}
		}
		// A visitor's booking is always checked against the business's hours, meetings, blocks
		// and calendar; with no reason named it is the business's first reason.
		if req.Reason == nil {
			first := ""
			req.Reason = &first
		}
	}

	// A booking for one of the business's reasons: one at a time per business, the slot checked
	// against its settings inside the lock, and the reason's length, type and label used.
	if req.Reason != nil && h.availability != nil {
		tx, err := h.service.client.Tx(r.Context())
		if err != nil {
			httpapi.Error(w, http.StatusInternalServerError, "create_failed", "failed to create meeting", nil)
			return
		}
		defer func() { _ = tx.Rollback() }()
		if _, err := tx.ExecContext(r.Context(), "SELECT pg_advisory_xact_lock(hashtextextended($1, 0))", "booking:"+tenantID.String()); err != nil {
			httpapi.Error(w, http.StatusInternalServerError, "create_failed", "failed to create meeting", nil)
			return
		}
		open, plan, err := h.availability.SlotOpen(r.Context(), tenantID, req.ScheduledAt, *req.Reason)
		if err != nil {
			h.logger.Warn("booking availability", zap.Error(err))
			httpapi.Error(w, http.StatusServiceUnavailable, "availability_failed", "could not check the calendar; try again shortly", nil)
			return
		}
		if !open {
			httpapi.Error(w, http.StatusConflict, "slot_unavailable", "that time is not free; check availability again", nil)
			return
		}
		minutes, key := plan.Settings.MinutesFor(plan.Reason), plan.Reason.Key
		req.DurationMinutes, req.MeetingType = &minutes, &key
		if req.Metadata == nil {
			req.Metadata = map[string]any{}
		}
		req.Metadata["booking_reason"] = map[string]any{"key": plan.Reason.Key, "label": plan.Reason.Label, "description": plan.Reason.Description}
		defer func() { _ = tx.Commit() }() // releases the lock once the meeting is saved
	}

	result, err := h.service.Create(r.Context(), CreateInput{
		TenantID:          tenantID,
		LeadID:            req.LeadID,
		ContactID:         req.ContactID,
		ExternalBookingID: req.ExternalBookingID,
		MeetingURL:        req.MeetingURL,
		ScheduledAt:       req.ScheduledAt,
		DurationMinutes:   req.DurationMinutes,
		MeetingType:       req.MeetingType,
		Notes:             req.Notes,
		Metadata:          req.Metadata,
		AttendeeEmail:     req.AttendeeEmail,
		AttendeeName:      req.AttendeeName,
		OrganizerEmail:    req.OrganizerEmail,
	})
	if err != nil {
		h.logger.Error("failed to create meeting", zap.Error(err))
		httpapi.Error(w, http.StatusInternalServerError, "create_failed", "failed to create meeting", nil)
		return
	}
	if visitor && req.LeadID != nil && h.qualify != nil {
		if err := h.qualify(r.Context(), tenantID, *req.LeadID); err != nil {
			h.logger.Warn("qualify lead from booking", zap.String("lead_id", req.LeadID.String()), zap.Error(err))
		}
	}

	httpapi.JSON(w, http.StatusCreated, result)
}

// List handles GET /api/v1/meetings
// @Summary List scheduled meetings
// @Description Returns paginated meetings with optional filters
// @Tags Meetings
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param status query string false "Filter by status: scheduled, completed, no_show, cancelled, rescheduled"
// @Param meeting_type query string false "Filter by type: product_demo, business_opportunity, follow_up, onboarding"
// @Param q query string false "Search attendee name or email (every word must match)"
// @Param order query string false "asc lists the soonest first; latest first by default"
// @Param booker query string false "existing: booked by an existing customer; new: everyone else"
// @Param date_from query string false "Filter meetings from date (RFC3339 or YYYY-MM-DD)"
// @Param date_to query string false "Filter meetings to date (RFC3339)"
// @Param limit query int false "Page size (default 20, max 100)"
// @Param offset query int false "Offset for pagination"
// @Success 200 {object} map[string]interface{}
// @Security bearerAuth
// @Router /meetings [get]
func (h *Handler) List(w http.ResponseWriter, r *http.Request) {
	tenantID, err := extractTenantID(r)
	if err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_tenant", "missing or invalid X-Tenant-ID header", nil)
		return
	}

	status := r.URL.Query().Get("status")
	meetingType := r.URL.Query().Get("meeting_type")
	dateFromStr := r.URL.Query().Get("date_from")
	dateToStr := r.URL.Query().Get("date_to")

	p := pagination.Parse(r)
	input := ListInput{
		TenantID:  tenantID,
		Search:    r.URL.Query().Get("q"),
		Ascending: r.URL.Query().Get("order") == "asc",
		Booker:    r.URL.Query().Get("booker"),
		Limit:     p.Limit,
		Offset:    p.Offset,
	}
	if status != "" {
		input.Status = &status
	}
	if meetingType != "" {
		input.MeetingType = &meetingType
	}
	// A plain date (YYYY-MM-DD) is accepted too, as the leads list does: date_to then covers
	// that whole day.
	if dateFromStr != "" {
		if t, err := time.Parse(time.RFC3339, dateFromStr); err == nil {
			input.DateFrom = &t
		} else if t, err := time.Parse("2006-01-02", dateFromStr); err == nil {
			input.DateFrom = &t
		}
	}
	if dateToStr != "" {
		if t, err := time.Parse(time.RFC3339, dateToStr); err == nil {
			input.DateTo = &t
		} else if t, err := time.Parse("2006-01-02", dateToStr); err == nil {
			eod := t.Add(24*time.Hour - time.Nanosecond)
			input.DateTo = &eod
		}
	}

	results, total, err := h.service.List(r.Context(), input)
	if err != nil {
		h.logger.Error("failed to list meetings", zap.Error(err))
		httpapi.Error(w, http.StatusInternalServerError, "list_failed", "failed to list meetings", nil)
		return
	}

	httpapi.JSON(w, http.StatusOK, pagination.NewResponse(results, total, p))
}

// Get handles GET /api/v1/meetings/{id}
// @Summary Get a scheduled meeting by ID
// @Tags Meetings
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param id path string true "Meeting UUID"
// @Success 200 {object} map[string]interface{}
// @Failure 404 {object} httpapi.ErrorResponse
// @Security bearerAuth
// @Router /meetings/{id} [get]
func (h *Handler) Get(w http.ResponseWriter, r *http.Request) {
	tenantID, err := extractTenantID(r)
	if err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_tenant", "missing or invalid X-Tenant-ID header", nil)
		return
	}

	meetingID, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_id", "invalid meeting ID", nil)
		return
	}

	result, err := h.service.Get(r.Context(), tenantID, meetingID)
	if err != nil {
		httpapi.Error(w, http.StatusNotFound, "not_found", "meeting not found", nil)
		return
	}

	httpapi.JSON(w, http.StatusOK, result)
}

// Update handles PUT /api/v1/meetings/{id}
// @Summary Update a scheduled meeting
// @Tags Meetings
// @Accept json
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param id path string true "Meeting UUID"
// @Param request body updateMeetingRequest true "Fields to update"
// @Success 200 {object} map[string]interface{}
// @Failure 400 {object} httpapi.ErrorResponse
// @Security bearerAuth
// @Router /meetings/{id} [put]
func (h *Handler) Update(w http.ResponseWriter, r *http.Request) {
	tenantID, err := extractTenantID(r)
	if err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_tenant", "missing or invalid X-Tenant-ID header", nil)
		return
	}

	meetingID, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_id", "invalid meeting ID", nil)
		return
	}

	var req updateMeetingRequest
	if err := httpapi.DecodeJSON(r, &req); err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_body", "invalid request body", nil)
		return
	}

	result, err := h.service.Update(r.Context(), tenantID, meetingID, UpdateInput{
		LeadID:            req.LeadID,
		ContactID:         req.ContactID,
		ExternalBookingID: req.ExternalBookingID,
		MeetingURL:        req.MeetingURL,
		ScheduledAt:       req.ScheduledAt,
		DurationMinutes:   req.DurationMinutes,
		MeetingType:       req.MeetingType,
		Status:            req.Status,
		Notes:             req.Notes,
		Metadata:          req.Metadata,
	})
	if err != nil {
		switch {
		case errors.Is(err, ErrInvalidStatus):
			httpapi.Error(w, http.StatusBadRequest, "invalid_status", "status must be scheduled, completed, no_show, cancelled or rescheduled", nil)
		case errors.Is(err, ErrSlotTaken):
			httpapi.Error(w, http.StatusConflict, "slot_taken", "another meeting now holds this time; book a new time instead", nil)
		case ent.IsNotFound(err):
			httpapi.Error(w, http.StatusNotFound, "not_found", "meeting not found", nil)
		default:
			h.logger.Error("failed to update meeting", zap.Error(err))
			httpapi.Error(w, http.StatusInternalServerError, "update_failed", "failed to update meeting", nil)
		}
		return
	}

	httpapi.JSON(w, http.StatusOK, result)
}

type rescheduleRequest struct {
	StartAt         time.Time `json:"start_at"`
	DurationMinutes int       `json:"duration_minutes,omitempty"`
	Reason          string    `json:"reason"`
}

// Reschedule handles POST /api/v1/meetings/{id}/reschedule (owner, 2026-12-01): a scheduled
// meeting moves to a new time with a reason; its Google Calendar invite moves too and Google emails
// the guest the new time with the reason.
// @Summary Reschedule a meeting
// @Tags Meetings
// @Accept json
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param id path string true "Meeting UUID"
// @Param request body rescheduleRequest true "New start time (RFC3339), optional length, reason"
// @Success 200 {object} map[string]interface{}
// @Failure 400 {object} httpapi.ErrorResponse
// @Failure 409 {object} httpapi.ErrorResponse
// @Security bearerAuth
// @Router /meetings/{id}/reschedule [post]
func (h *Handler) Reschedule(w http.ResponseWriter, r *http.Request) {
	tenantID, err := extractTenantID(r)
	if err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_tenant", "missing or invalid X-Tenant-ID header", nil)
		return
	}
	meetingID, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_id", "invalid meeting ID", nil)
		return
	}
	var req rescheduleRequest
	if err := httpapi.DecodeJSON(r, &req); err != nil || req.StartAt.IsZero() {
		httpapi.Error(w, http.StatusBadRequest, "invalid_body", "start_at (RFC3339) and reason are required", nil)
		return
	}
	if req.DurationMinutes < 0 || req.DurationMinutes > 480 {
		httpapi.Error(w, http.StatusBadRequest, "invalid_body", "duration_minutes must be between 1 and 480", nil)
		return
	}
	by := ""
	if c, ok := authclient.ClaimsFromContext(r.Context()); ok && c != nil {
		by = c.Email
	}
	result, err := h.service.Reschedule(r.Context(), tenantID, meetingID, RescheduleInput{
		StartAt: req.StartAt, DurationMinutes: req.DurationMinutes, Reason: req.Reason, By: by})
	if err != nil {
		switch {
		case errors.Is(err, ErrReasonRequired), errors.Is(err, ErrPastTime):
			httpapi.Error(w, http.StatusBadRequest, "invalid_body", err.Error(), nil)
		case errors.Is(err, ErrNotReschedulable):
			httpapi.Error(w, http.StatusConflict, "not_scheduled", err.Error(), nil)
		case errors.Is(err, ErrSlotTaken):
			httpapi.Error(w, http.StatusConflict, "slot_taken", "another meeting holds that time; pick another", nil)
		case ent.IsNotFound(err):
			httpapi.Error(w, http.StatusNotFound, "not_found", "meeting not found", nil)
		default:
			h.logger.Error("failed to reschedule meeting", zap.Error(err))
			httpapi.Error(w, http.StatusInternalServerError, "reschedule_failed", "failed to reschedule the meeting", nil)
		}
		return
	}
	httpapi.JSON(w, http.StatusOK, result)
}

// Delete handles DELETE /api/v1/meetings/{id} (admins only, see rbac write_gate recordDelete).
// @Summary Delete a meeting for good
// @Description Removes the meeting and its Google Calendar event. A meeting still on is cancelled to the guest by Google first.
// @Tags Meetings
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param id path string true "Meeting UUID"
// @Success 200 {object} map[string]interface{}
// @Failure 404 {object} httpapi.ErrorResponse
// @Security bearerAuth
// @Router /meetings/{id} [delete]
func (h *Handler) Delete(w http.ResponseWriter, r *http.Request) {
	tenantID, err := extractTenantID(r)
	if err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_tenant", "missing or invalid X-Tenant-ID header", nil)
		return
	}
	meetingID, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_id", "invalid meeting ID", nil)
		return
	}
	warning, err := h.service.Delete(r.Context(), tenantID, meetingID)
	if err != nil {
		if ent.IsNotFound(err) {
			httpapi.Error(w, http.StatusNotFound, "not_found", "meeting not found", nil)
			return
		}
		h.logger.Error("failed to delete meeting", zap.Error(err))
		httpapi.Error(w, http.StatusInternalServerError, "delete_failed", "failed to delete meeting", nil)
		return
	}
	out := map[string]any{"deleted": true}
	if warning != "" {
		out["calendar_warning"] = warning
	}
	httpapi.JSON(w, http.StatusOK, out)
}

// GetBookingSettings handles GET /api/v1/tenant/booking: the business's booking settings with the
// platform defaults filled in (Settings > Booking).
// @Summary Booking settings
// @Tags Meetings
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Success 200 {object} map[string]interface{}
// @Security bearerAuth
// @Router /tenant/booking [get]
func (h *Handler) GetBookingSettings(w http.ResponseWriter, r *http.Request) {
	tenantID, err := extractTenantID(r)
	if err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_tenant", "missing or invalid X-Tenant-ID header", nil)
		return
	}
	httpapi.JSON(w, http.StatusOK, LoadBookingSettings(r.Context(), h.service.client, tenantID))
}

// PutBookingSettings handles PUT /api/v1/tenant/booking (admins only): meeting length, gap,
// start spacing, notice, how far ahead, closed dates, per-day hours and booking reasons.
// @Summary Save booking settings
// @Tags Meetings
// @Accept json
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Success 200 {object} map[string]interface{}
// @Failure 400 {object} httpapi.ErrorResponse
// @Security bearerAuth
// @Router /tenant/booking [put]
func (h *Handler) PutBookingSettings(w http.ResponseWriter, r *http.Request) {
	tenantID, err := extractTenantID(r)
	if err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_tenant", "missing or invalid X-Tenant-ID header", nil)
		return
	}
	var in BookingSettings
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&in); err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_body", "invalid request body", nil)
		return
	}
	out, err := SaveBookingSettings(r.Context(), h.service.client, tenantID, in)
	if errors.Is(err, ErrInvalidBookingSettings) {
		httpapi.Error(w, http.StatusBadRequest, "invalid_settings", err.Error(), nil)
		return
	}
	if err != nil {
		h.logger.Error("save booking settings", zap.Error(err))
		httpapi.Error(w, http.StatusInternalServerError, "save_failed", "could not save the booking settings", nil)
		return
	}
	httpapi.JSON(w, http.StatusOK, out)
}

// extractTenantID extracts tenant ID from X-Tenant-ID header.
// ListBlocks handles GET /api/v1/meetings/blocks: the business's upcoming time blocks (busy times
// booking never offers), optionally only those overlapping [from, to).
// @Summary List time blocks
// @Tags Meetings
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param from query string false "RFC3339; blocks ending after this"
// @Param to query string false "RFC3339; blocks starting before this"
// @Success 200 {object} map[string]interface{}
// @Security bearerAuth
// @Router /meetings/blocks [get]
func (h *Handler) ListBlocks(w http.ResponseWriter, r *http.Request) {
	tenantID, err := extractTenantID(r)
	if err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_tenant", "missing or invalid X-Tenant-ID header", nil)
		return
	}
	from, to := time.Now(), time.Time{}
	if v := r.URL.Query().Get("from"); v != "" {
		if from, err = time.Parse(time.RFC3339, v); err != nil {
			httpapi.Error(w, http.StatusBadRequest, "invalid_from", "from must be RFC3339", nil)
			return
		}
	}
	if v := r.URL.Query().Get("to"); v != "" {
		if to, err = time.Parse(time.RFC3339, v); err != nil {
			httpapi.Error(w, http.StatusBadRequest, "invalid_to", "to must be RFC3339", nil)
			return
		}
	}
	out := []TimeBlock{}
	for _, b := range LoadTimeBlocks(r.Context(), h.service.client, tenantID) {
		if b.EndAt.After(from) && (to.IsZero() || b.StartAt.Before(to)) {
			out = append(out, b)
		}
	}
	httpapi.JSON(w, http.StatusOK, map[string]any{"data": out, "total": len(out)})
}

// CreateBlock handles POST /api/v1/meetings/blocks: marks a stretch of time busy so booking never
// offers it. Meetings already booked in it stay booked and come back as overlaps to reschedule.
// @Summary Add a time block
// @Tags Meetings
// @Accept json
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param request body TimeBlockInput true "Block"
// @Success 201 {object} AddBlockResult
// @Failure 400 {object} httpapi.ErrorResponse
// @Security bearerAuth
// @Router /meetings/blocks [post]
func (h *Handler) CreateBlock(w http.ResponseWriter, r *http.Request) {
	tenantID, err := extractTenantID(r)
	if err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_tenant", "missing or invalid X-Tenant-ID header", nil)
		return
	}
	var in TimeBlockInput
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&in); err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_body", "invalid request body", nil)
		return
	}
	by := ""
	if c, ok := authclient.ClaimsFromContext(r.Context()); ok && c != nil {
		by = c.Email
	}
	res, err := AddTimeBlock(r.Context(), h.service.client, tenantID, in, by, time.Now())
	if err != nil {
		if errors.Is(err, ErrInvalidBlock) {
			httpapi.Error(w, http.StatusBadRequest, "invalid_block", err.Error(), nil)
			return
		}
		h.logger.Error("add time block", zap.String("tenant_id", tenantID.String()), zap.Error(err))
		httpapi.Error(w, http.StatusInternalServerError, "block_failed", "could not save the block", nil)
		return
	}
	httpapi.JSON(w, http.StatusCreated, res)
}

// DeleteBlock handles DELETE /api/v1/meetings/blocks/{blockId}: the time is bookable again.
// @Summary Remove a time block
// @Tags Meetings
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param blockId path string true "Block id"
// @Success 204
// @Failure 404 {object} httpapi.ErrorResponse
// @Security bearerAuth
// @Router /meetings/blocks/{blockId} [delete]
func (h *Handler) DeleteBlock(w http.ResponseWriter, r *http.Request) {
	tenantID, err := extractTenantID(r)
	if err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_tenant", "missing or invalid X-Tenant-ID header", nil)
		return
	}
	switch err := DeleteTimeBlock(r.Context(), h.service.client, tenantID, chi.URLParam(r, "blockId"), time.Now()); {
	case errors.Is(err, ErrBlockNotFound):
		httpapi.Error(w, http.StatusNotFound, "not_found", "time block not found", nil)
	case err != nil:
		h.logger.Error("delete time block", zap.String("tenant_id", tenantID.String()), zap.Error(err))
		httpapi.Error(w, http.StatusInternalServerError, "block_failed", "could not remove the block", nil)
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}

func extractTenantID(r *http.Request) (uuid.UUID, error) {
	header := r.Header.Get("X-Tenant-ID")
	if header == "" {
		return uuid.UUID{}, fmt.Errorf("X-Tenant-ID header is required")
	}
	return uuid.Parse(header)
}
