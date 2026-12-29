package contacts

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/contact"
)

// RecordPurchase notes a new purchase on its buyer: one more order, the date of the newest one, and
// the customer stage. Segments such as "no purchase in 60 days" read these columns, and nothing
// wrote them before 2026-12-29. Purchases from before that are filled by database.ApplyFixups.
func RecordPurchase(ctx context.Context, db *ent.Client, tenantID, contactID uuid.UUID, at time.Time) error {
	buyer := contact.And(contact.ID(contactID), contact.TenantID(tenantID))
	if err := db.Contact.Update().Where(buyer).AddTotalOrders(1).Exec(ctx); err != nil {
		return fmt.Errorf("count purchase: %w", err)
	}
	if err := db.Contact.Update().Where(buyer, contact.Or(contact.LastOrderAtIsNil(), contact.LastOrderAtLT(at))).
		SetLastOrderAt(at).Exec(ctx); err != nil {
		return fmt.Errorf("date purchase: %w", err)
	}
	if err := db.Contact.Update().Where(buyer, contact.LifecycleStageIn("subscriber", "lead", "prospect")).
		SetLifecycleStage("customer").Exec(ctx); err != nil {
		return fmt.Errorf("buyer stage: %w", err)
	}
	return nil
}
