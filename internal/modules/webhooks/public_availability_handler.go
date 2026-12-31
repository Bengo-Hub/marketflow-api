package webhooks

import (
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	ratelimit "github.com/Bengo-Hub/shared-ratelimit"

	"github.com/bengobox/marketflow-api/internal/ent/scheduledmeeting"
	"github.com/bengobox/marketflow-api/internal/ent/tenant"
	"github.com/bengobox/marketflow-api/internal/httpapi"
	"github.com/bengobox/marketflow-api/internal/integrations/gcal"
	mfmiddleware "github.com/bengobox/marketflow-api/internal/middleware"
	"github.com/bengobox/marketflow-api/internal/modules/leads"
	"github.com/bengobox/marketflow-api/internal/modules/meetings"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"
)

const defaultTenantTimezone = "Africa/Nairobi"

func (h *PublicHandler) resolveTenantForBooking(w http.ResponseWriter, r *http.Request) (uuid.UUID, string, bool) {
	slug := chi.URLParam(r, "slug")
	if slug == "" {
		httpapi.Error(w, http.StatusBadRequest, "invalid_slug", "slug is required", nil)
		return uuid.Nil, "", false
	}
	t, err := h.entClient.Tenant.Query().
		Where(tenant.SlugEQ(slug), tenant.StatusEQ("active")).
		Only(r.Context())
	if err != nil {
		httpapi.Error(w, http.StatusNotFound, "tenant_not_found", "no tenant for slug", nil)
		return uuid.Nil, "", false
	}
	tz := defaultTenantTimezone
	if t.Timezone != nil && *t.Timezone != "" {
		tz = *t.Timezone
	}
	return t.ID, tz, true
}

// WithAvailability makes the booking page use the business's booking settings (hours from the
// SSO, its overrides, closed dates, meeting length, gap and reasons) instead of the old Google-only
// slots (owner 2026-11-29).
func (h *PublicHandler) WithAvailability(a *meetings.Availability) *PublicHandler {
	h.availability = a
	return h
}

// BookingOptions handles GET /api/v1/public/book/{slug}/options: what a visitor can book.
// @Summary Public booking options
// @Description The business's booking reasons, meeting length, time zone and how far ahead it can be booked.
// @Tags Public
// @Produce json
// @Param slug path string true "Tenant URL slug"
// @Success 200 {object} map[string]interface{}
// @Router /public/book/{slug}/options [get]
func (h *PublicHandler) BookingOptions(w http.ResponseWriter, r *http.Request) {
	tenantID, tz, ok := h.resolveTenantForBooking(w, r)
	if !ok {
		return
	}
	set := meetings.LoadBookingSettings(r.Context(), h.entClient, tenantID)
	reasons := make([]map[string]any, 0, len(set.Reasons))
	for _, rs := range set.Reasons {
		reasons = append(reasons, map[string]any{"key": rs.Key, "label": rs.Label, "description": rs.Description,
			"duration_minutes": set.MinutesFor(rs)})
	}
	httpapi.JSON(w, http.StatusOK, map[string]any{"reasons": reasons, "timezone": tz,
		"duration_minutes": set.DurationMinutes, "max_days_ahead": set.MaxDaysAhead})
}

// BookingDays handles GET /api/v1/public/book/{slug}/days?from&to&reason: the dates in the range
// (at most 62 days) that have at least one free slot, so the page greys out the rest.
// @Summary Public bookable days
// @Tags Public
// @Produce json
// @Param slug path string true "Tenant URL slug"
// @Param from query string true "YYYY-MM-DD"
// @Param to query string true "YYYY-MM-DD"
// @Param reason query string false "Booking reason key"
// @Success 200 {object} map[string]interface{}
// @Router /public/book/{slug}/days [get]
func (h *PublicHandler) BookingDays(w http.ResponseWriter, r *http.Request) {
	tenantID, _, ok := h.resolveTenantForBooking(w, r)
	if !ok {
		return
	}
	if h.availability == nil {
		httpapi.Error(w, http.StatusServiceUnavailable, "unavailable", "booking is not available", nil)
		return
	}
	q := r.URL.Query()
	plan, err := h.availability.Plan(r.Context(), tenantID, q.Get("from"), q.Get("to"), q.Get("reason"))
	if err != nil {
		h.availabilityFailed(w, tenantID, err)
		return
	}
	days := []string{}
	for d, slots := range plan.Slots {
		if len(slots) > 0 {
			days = append(days, d)
		}
	}
	slices.Sort(days)
	httpapi.JSON(w, http.StatusOK, map[string]any{"days": days, "timezone": plan.Location.String()})
}

func (h *PublicHandler) availabilityFailed(w http.ResponseWriter, tenantID uuid.UUID, err error) {
	if errors.Is(err, meetings.ErrInvalidBookingSettings) {
		httpapi.Error(w, http.StatusBadRequest, "invalid_request", err.Error(), nil)
		return
	}
	h.logger.Error("compute availability failed", zap.String("tenant_id", tenantID.String()), zap.Error(err))
	httpapi.Error(w, http.StatusServiceUnavailable, "availability_failed", "could not check the calendar; try again shortly", nil)
}

// GetAvailability handles GET /api/v1/public/availability/{slug}
// @Summary Public booking availability
// @Description Returns the open time slots on the given date for the reason (the business's hours, closed dates, meetings, calendar busy times and gap between meetings).
// @Tags Public
// @Produce json
// @Param slug path string true "Tenant URL slug"
// @Param date query string true "Date to check, YYYY-MM-DD"
// @Param reason query string false "Booking reason key"
// @Success 200 {object} map[string]interface{}
// @Failure 400 {object} httpapi.ErrorResponse
// @Failure 404 {object} httpapi.ErrorResponse
// @Router /public/availability/{slug} [get]
func (h *PublicHandler) GetAvailability(w http.ResponseWriter, r *http.Request) {
	tenantID, tz, ok := h.resolveTenantForBooking(w, r)
	if !ok {
		return
	}

	dateStr := r.URL.Query().Get("date")
	if dateStr == "" {
		httpapi.Error(w, http.StatusBadRequest, "missing_date", "date query param (YYYY-MM-DD) is required", nil)
		return
	}
	date, err := time.Parse("2006-01-02", dateStr)
	if err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_date", "date must be YYYY-MM-DD", nil)
		return
	}
	if h.availability != nil {
		plan, err := h.availability.Plan(r.Context(), tenantID, dateStr, dateStr, r.URL.Query().Get("reason"))
		if err != nil {
			h.availabilityFailed(w, tenantID, err)
			return
		}
		out := make([]map[string]any, 0, len(plan.Slots[dateStr]))
		for _, s := range plan.Slots[dateStr] {
			out = append(out, map[string]any{"start": s.Start.Format(time.RFC3339), "end": s.End.Format(time.RFC3339)})
		}
		// Booking works without a calendar now; connected only says whether Google was read.
		httpapi.JSON(w, http.StatusOK, map[string]any{"connected": true, "calendar": plan.Connected,
			"timezone": plan.Location.String(), "date": dateStr, "slots": out})
		return
	}

	slots, err := h.availabilitySvc.ComputeSlots(r.Context(), tenantID.String(), date, tz)
	if err != nil {
		if errors.Is(err, gcal.ErrNotConnected) {
			httpapi.JSON(w, http.StatusOK, map[string]any{"connected": false, "slots": []any{}})
			return
		}
		h.logger.Error("compute availability failed", zap.String("tenant_id", tenantID.String()), zap.Error(err))
		httpapi.Error(w, http.StatusInternalServerError, "availability_failed", "could not compute availability", nil)
		return
	}

	out := make([]map[string]any, 0, len(slots))
	for _, s := range slots {
		out = append(out, map[string]any{
			"start": s.Start.Format(time.RFC3339),
			"end":   s.End.Format(time.RFC3339),
		})
	}
	httpapi.JSON(w, http.StatusOK, map[string]any{
		"connected": true,
		"timezone":  tz,
		"date":      dateStr,
		"slots":     out,
	})
}

type publicBookingInput struct {
	SlotStart string `json:"slot_start"`
	Name      string `json:"name"`
	Email     string `json:"email"`
	Phone     string `json:"phone"`
	// LeadID is accepted so an older page's body still decodes, and ignored (OWASP M2): a public
	// caller cannot attach a booking to an existing lead.
	LeadID      string `json:"lead_id"`
	Notes       string `json:"notes"`
	MeetingType string `json:"meeting_type"`
	// Reason is the business's booking reason key (Settings > Booking); unknown keys get the first.
	Reason string `json:"reason"`
	// The page's utm_* tags and click ids, kept on the booking's lead like a funnel lead's.
	bookingAttribution
}

// bookingLead is the lead a booking makes, with the visit's attribution.
func bookingLead(tenantID uuid.UUID, in publicBookingInput, email, name string, meta map[string]any) leads.CreateInput {
	src, medium, campaign, extra := in.leadFields()
	for k, v := range extra {
		meta[k] = v
	}
	// The phone was accepted but never saved before 2026-12-01 (Martin's booking had none).
	phone := strings.TrimSpace(in.Phone)
	return leads.CreateInput{TenantID: tenantID, Source: "booking", LeadType: "customer", Email: &email, Phone: &phone,
		FirstName: &name, UTMSource: src, UTMMedium: medium, UTMCampaign: campaign, Metadata: meta, RequireContact: true}
}

// maxBookingNotes caps the notes kept on the booking's lead.
const maxBookingNotes = 1000

// truncateRunes keeps at most n runes of s.
func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}

// CreateBooking handles POST /api/v1/public/book/{slug}
// @Summary Public booking creation
// @Description Books a meeting slot on the tenant's linked Google Calendar. Re-validates the slot is still open immediately before creating it.
// @Tags Public
// @Accept json
// @Produce json
// @Param slug path string true "Tenant URL slug"
// @Param request body publicBookingInput true "Booking data"
// @Success 201 {object} map[string]interface{}
// @Failure 400 {object} httpapi.ErrorResponse
// @Failure 404 {object} httpapi.ErrorResponse
// @Failure 409 {object} httpapi.ErrorResponse
// @Router /public/book/{slug} [post]
func (h *PublicHandler) CreateBooking(w http.ResponseWriter, r *http.Request) {
	tenantID, tz, ok := h.resolveTenantForBooking(w, r)
	if !ok {
		return
	}
	// The booking is this tenant's, so its usage is too; the visitor's own X-Tenant-ID never counts.
	mfmiddleware.SetUsageTenant(r.Context(), tenantID.String())

	var in publicBookingInput
	if err := httpapi.DecodeJSON(r, &in); err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_body", "invalid JSON body", nil)
		return
	}
	if strings.TrimSpace(in.Name) == "" {
		httpapi.Error(w, http.StatusBadRequest, "invalid_name", "Enter your name.", nil)
		return
	}
	// Email AND phone on every booking (owner, 2026-12-01); the phone reaches the lead.
	in.Phone = strings.TrimSpace(in.Phone)
	if cerr := leads.CheckContact(&in.Email, &in.Phone); cerr != nil {
		httpapi.Error(w, http.StatusBadRequest, cerr.Code, cerr.Message, nil)
		return
	}
	// The invite goes from the tenant's calendar to this address (OWASP M2): only a plain, valid one.
	email, valid := meetings.NormalizeAttendeeEmail(in.Email)
	if !valid {
		httpapi.Error(w, http.StatusBadRequest, "invalid_email", "enter a valid email address", nil)
		return
	}
	in.Email = email
	in.Name = strings.TrimSpace(in.Name)
	if in.Name == "" || len([]rune(in.Name)) > 120 {
		httpapi.Error(w, http.StatusBadRequest, "invalid_name", "name is required (at most 120 characters)", nil)
		return
	}
	slotStart, err := time.Parse(time.RFC3339, in.SlotStart)
	if err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_slot", "slot_start must be RFC3339", nil)
		return
	}
	if slotStart.Before(time.Now()) {
		httpapi.Error(w, http.StatusBadRequest, "slot_in_past", "slot_start must be in the future", nil)
		return
	}

	// The booking settings path (owner 2026-11-29): one booking at a time per business (an
	// advisory lock held until the meeting is saved), the slot checked again inside it against the
	// business's hours, meetings, calendar and gap, and the meeting made with the chosen reason.
	if h.availability != nil {
		h.bookWithSettings(w, r, tenantID, slotStart, in)
		return
	}

	// Re-validate the slot is still open right before booking it: re-query
	// FreeBusy (catches concurrent bookings on the same calendar) and check
	// for a conflicting local ScheduledMeeting row (catches a prior booking
	// whose gcal push silently failed, per Service.Create's non-fatal sync).
	slots, err := h.availabilitySvc.ComputeSlots(r.Context(), tenantID.String(), slotStart, tz)
	if err != nil {
		if errors.Is(err, gcal.ErrNotConnected) {
			httpapi.Error(w, http.StatusConflict, "not_connected", "this tenant hasn't connected a calendar", nil)
			return
		}
		h.logger.Error("re-validate availability failed", zap.String("tenant_id", tenantID.String()), zap.Error(err))
		httpapi.Error(w, http.StatusInternalServerError, "availability_failed", "could not verify availability", nil)
		return
	}
	if !slotStillOpen(slotStart, slots) {
		httpapi.Error(w, http.StatusConflict, "slot_unavailable", "that time is no longer available", nil)
		return
	}
	conflict, err := h.entClient.ScheduledMeeting.Query().
		Where(
			scheduledmeeting.TenantID(tenantID),
			scheduledmeeting.ScheduledAt(slotStart),
			scheduledmeeting.StatusEQ("scheduled"),
		).
		Exist(r.Context())
	if err != nil {
		h.logger.Error("conflict check failed", zap.String("tenant_id", tenantID.String()), zap.Error(err))
		httpapi.Error(w, http.StatusInternalServerError, "availability_failed", "could not verify availability", nil)
		return
	}
	if conflict {
		httpapi.Error(w, http.StatusConflict, "slot_unavailable", "that time is no longer available", nil)
		return
	}

	// The daily caps (per visitor address, per invited address, per tenant), checked once the slot
	// is known to be open, so a visitor retrying a taken slot does not use them up.
	if err := h.bookingGuard.Allow(r.Context(), tenantID, in.Email, ratelimit.ClientIP(r)); errors.Is(err, meetings.ErrBookingLimit) {
		httpapi.Error(w, http.StatusTooManyRequests, "booking_limit", err.Error(), nil)
		return
	}

	// A public caller never names a lead (lead_id is accepted for older pages and ignored): each
	// booking makes its own lead. The visitor's notes stay on that lead; the calendar invite
	// carries none of the visitor's text beyond their name.
	email, name := in.Email, in.Name
	leadMeta := map[string]any{
		"captured_via": "booking_widget",
		"captured_at":  time.Now().UTC().Format(time.RFC3339),
		"page":         "/book/" + url.PathEscape(chi.URLParam(r, "slug")),
		"user_agent":   r.UserAgent(),
	}
	if notes := strings.TrimSpace(in.Notes); notes != "" {
		leadMeta["booking_notes"] = truncateRunes(notes, maxBookingNotes)
	}
	party, err := h.leadService.CaptureBooking(r.Context(), bookingLead(tenantID, in, email, name, leadMeta))
	if err != nil {
		h.logger.Error("lead create for booking failed", zap.String("tenant_id", tenantID.String()), zap.Error(err))
		httpapi.Error(w, http.StatusInternalServerError, "create_failed", "could not create lead", nil)
		return
	}
	leadID := party.LeadID()

	// Only a known type: the type names the invite's title.
	meetingType := meetings.BookableMeetingType(in.MeetingType)
	createInput := meetings.CreateInput{
		TenantID:      tenantID,
		LeadID:        leadID,
		ContactID:     party.ContactID(),
		ScheduledAt:   slotStart,
		MeetingType:   &meetingType,
		Metadata:      party.Match.Metadata(),
		AttendeeEmail: &in.Email,
		AttendeeName:  &in.Name,
	}
	meeting, err := h.meetingService.Create(r.Context(), createInput)
	if err != nil {
		h.logger.Error("meeting create for booking failed", zap.String("tenant_id", tenantID.String()), zap.Error(err))
		httpapi.Error(w, http.StatusInternalServerError, "create_failed", "could not create booking", nil)
		return
	}

	if leadID != nil {
		if err := h.leadService.QualifyIfOpen(r.Context(), tenantID, *leadID); err != nil {
			h.logger.Warn("failed to qualify lead from booking",
				zap.String("lead_id", leadID.String()), zap.Error(err))
		}
	}

	// The same fields whoever booked (no lead id): the page must not tell a known customer's
	// address from a new one.
	resp := map[string]any{
		"meeting_id":   meeting.ID,
		"scheduled_at": meeting.ScheduledAt,
	}
	if meeting.MeetingURL != nil {
		resp["meeting_url"] = *meeting.MeetingURL
	}
	if meeting.GoogleEventLink != nil {
		resp["google_event_link"] = *meeting.GoogleEventLink
	}
	httpapi.JSON(w, http.StatusCreated, resp)
}

// maxVisitorNote caps the visitor's "what would you like to cover?" note.
const maxVisitorNote = 300

// bookWithSettings books a slot under the business's booking settings.
func (h *PublicHandler) bookWithSettings(w http.ResponseWriter, r *http.Request, tenantID uuid.UUID, slotStart time.Time, in publicBookingInput) {
	ctx := r.Context()
	tx, err := h.entClient.Tx(ctx)
	if err != nil {
		h.logger.Error("booking lock", zap.Error(err))
		httpapi.Error(w, http.StatusInternalServerError, "create_failed", "could not create booking", nil)
		return
	}
	defer func() { _ = tx.Rollback() }() // no-op after Commit
	if _, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1, 0))", "booking:"+tenantID.String()); err != nil {
		h.logger.Error("booking lock", zap.Error(err))
		httpapi.Error(w, http.StatusInternalServerError, "create_failed", "could not create booking", nil)
		return
	}
	open, plan, err := h.availability.SlotOpen(ctx, tenantID, slotStart, in.Reason)
	if err != nil {
		h.availabilityFailed(w, tenantID, err)
		return
	}
	if !open {
		httpapi.Error(w, http.StatusConflict, "slot_unavailable", "that time is no longer available", nil)
		return
	}
	if err := h.bookingGuard.Allow(ctx, tenantID, in.Email, ratelimit.ClientIP(r)); errors.Is(err, meetings.ErrBookingLimit) {
		httpapi.Error(w, http.StatusTooManyRequests, "booking_limit", err.Error(), nil)
		return
	}

	reason := plan.Reason
	note := truncateRunes(strings.TrimSpace(in.Notes), maxVisitorNote)
	email, name := in.Email, in.Name
	leadMeta := map[string]any{
		"captured_via":   "booking_widget",
		"captured_at":    time.Now().UTC().Format(time.RFC3339),
		"booking_reason": reason.Label,
		"page":           "/book/" + url.PathEscape(chi.URLParam(r, "slug")),
		"user_agent":     r.UserAgent(),
	}
	if note != "" {
		leadMeta["booking_notes"] = note
	}
	leadIn := bookingLead(tenantID, in, email, name, leadMeta)
	leadIn.Interest = &reason.Label
	party, err := h.leadService.CaptureBooking(ctx, leadIn)
	if err != nil {
		h.logger.Error("lead create for booking failed", zap.String("tenant_id", tenantID.String()), zap.Error(err))
		httpapi.Error(w, http.StatusInternalServerError, "create_failed", "could not create lead", nil)
		return
	}
	// The visitor's note stays on the meeting and lead, off the calendar invite (OWASP M2): the
	// invite carries only the business's own reason name and description.
	md := map[string]any{"booking_reason": map[string]any{"key": reason.Key, "label": reason.Label, "description": reason.Description}}
	if note != "" {
		md["booking_notes"] = note
	}
	for k, v := range party.Match.Metadata() {
		md[k] = v
	}
	minutes := plan.Settings.MinutesFor(reason)
	meetingType := reason.Key
	meeting, err := h.meetingService.Create(ctx, meetings.CreateInput{TenantID: tenantID, LeadID: party.LeadID(), ContactID: party.ContactID(),
		ScheduledAt: slotStart, DurationMinutes: &minutes, MeetingType: &meetingType, Metadata: md, AttendeeEmail: &email, AttendeeName: &name})
	if err != nil {
		h.logger.Error("meeting create for booking failed", zap.String("tenant_id", tenantID.String()), zap.Error(err))
		httpapi.Error(w, http.StatusInternalServerError, "create_failed", "could not create booking", nil)
		return
	}
	if err := tx.Commit(); err != nil {
		h.logger.Warn("booking lock release", zap.Error(err))
	}
	if party.Lead != nil {
		if err := h.leadService.QualifyIfOpen(ctx, tenantID, party.Lead.ID); err != nil {
			h.logger.Warn("failed to qualify lead from booking", zap.String("lead_id", party.Lead.ID.String()), zap.Error(err))
		}
	}
	// The same fields whoever booked (no lead id), so the page cannot tell a known customer apart.
	resp := map[string]any{"meeting_id": meeting.ID, "scheduled_at": meeting.ScheduledAt,
		"reason": reason.Label, "duration_minutes": minutes}
	if meeting.MeetingURL != nil {
		resp["meeting_url"] = *meeting.MeetingURL
	}
	if meeting.GoogleEventLink != nil {
		resp["google_event_link"] = *meeting.GoogleEventLink
	}
	httpapi.JSON(w, http.StatusCreated, resp)
}

func slotStillOpen(start time.Time, slots []gcal.Slot) bool {
	for _, s := range slots {
		if s.Start.Equal(start) {
			return true
		}
	}
	return false
}
