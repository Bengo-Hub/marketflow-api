package worker

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/modules/contacts"
	"github.com/bengobox/marketflow-api/internal/modules/leads"
)

// saleTotal is a sale's amount: the point of sale and the online shop send total_amount. The
// consumers read "total" until 2026-12-29, so all 2,060 sales stood on their timeline as 0.00 and
// the ad accounts were told a value of 0.
type saleTotal struct {
	TotalAmount flexAmount `json:"total_amount"`
	Total       flexAmount `json:"total"`
}

func (t saleTotal) amount() float64 {
	if t.TotalAmount != 0 {
		return float64(t.TotalAmount)
	}
	return float64(t.Total)
}

// saleDay is when a sale happened: its own date when it carries a readable one that is not ahead of
// now, so a sale entered late stands at its real place on the timeline.
func saleDay(date string, now time.Time) time.Time {
	if t, err := time.Parse(time.RFC3339, date); err == nil && !t.IsZero() && t.Before(now) {
		return t
	}
	return now
}

// recordSale does what a purchase means beyond its timeline entry: the buyer's order count and
// date, once per entry (logged), and their lead becomes a customer. An error is returned, so the
// event is delivered again; both parts are safe to repeat.
func recordSale(ctx context.Context, db *ent.Client, svc *leads.Service, logger *zap.Logger, tenantID, contactID uuid.UUID, sale leads.Sale, logged bool) error {
	if logged {
		if err := contacts.RecordPurchase(ctx, db, tenantID, contactID, sale.At); err != nil {
			// The next start of the service counts it from the timeline (database.ApplyFixups).
			logger.Warn("purchase not counted on the contact", zap.String("contact_id", contactID.String()), zap.Error(err))
		}
	}
	if svc == nil {
		return nil
	}
	if _, err := svc.ConvertOnSale(ctx, tenantID, leads.Buyer{ContactID: contactID}, sale); err != nil {
		return fmt.Errorf("sale %s: %w", sale.Ref, err)
	}
	return nil
}
