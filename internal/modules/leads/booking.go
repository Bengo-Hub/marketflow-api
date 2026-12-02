package leads

import (
	"context"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/modules/contacts"
)

// A booking from someone the CRM already knows as a customer (a tenant owner on the platform CRM,
// or a business's own customer) is not a new lead (owner, 2026-12-02). Their existing lead, if any,
// is reused and tagged; otherwise no lead is made, so nothing that runs on lead.created (nurture,
// scoring, the new lead alert, the NewLead ad conversion) fires for them. The meeting still links
// to their contact and the booking alert still tells the team.

// BookingCapture is what a booking did with the visitor.
type BookingCapture struct {
	// Lead is the booking's lead: new, or the person's existing one. Nil for a known customer
	// with no lead.
	Lead *ent.Lead
	// Created and ActivityID are Capture's: a new lead, or the activity a repeat submission made.
	Created    bool
	ActivityID uuid.UUID
	// Match is the CRM contact the visitor's email or phone belongs to (zero when none).
	Match contacts.Match
}

// ContactID is the matched contact's id, or nil.
func (b BookingCapture) ContactID() *uuid.UUID {
	if !b.Match.Found() {
		return nil
	}
	id := b.Match.ContactID
	return &id
}

// LeadID is the lead's id, or nil.
func (b BookingCapture) LeadID() *uuid.UUID {
	if b.Lead == nil {
		return nil
	}
	id := b.Lead.ID
	return &id
}

// CaptureBooking saves a booking's visitor through Capture: a known customer keeps their existing
// lead (tagged existing_customer) or gets none; anyone else is a lead as before. The match is
// returned for the meeting, which links to any matched contact, customer or not.
func (s *Service) CaptureBooking(ctx context.Context, in CreateInput) (BookingCapture, error) {
	res, err := s.Capture(ctx, in)
	if err != nil {
		return BookingCapture{}, err
	}
	return BookingCapture{Lead: res.Lead, Created: res.Created, ActivityID: res.ActivityID, Match: res.Match}, nil
}

// QualifyIfOpen moves a lead that booked a call to qualified, only from new or contacted: a lead
// already qualified, converted, won or lost keeps its status.
func (s *Service) QualifyIfOpen(ctx context.Context, tenantID, leadID uuid.UUID) error {
	l, err := s.Get(ctx, tenantID, leadID)
	if err != nil || (l.Status != "new" && l.Status != "contacted") {
		return err
	}
	q := "qualified"
	_, err = s.Update(ctx, tenantID, leadID, UpdateInput{Status: &q})
	return err
}
