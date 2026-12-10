package worker

import (
	"context"
	"testing"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/activity"
)

// Vera's earlier answers in the same DM thread count towards the cap; other contacts' DMs, DMs she
// did not answer and the item being answered do not.
func TestVeraDMAnswers(t *testing.T) {
	db := openWorkerTestDB(t)
	ctx := context.Background()
	tid := uuid.New()
	if _, err := db.Tenant.Create().SetID(tid).SetName("DM cap " + tid.String()).SetSlug("dmcap-" + tid.String()).Save(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = db.Activity.Delete().Where(activity.TenantID(tid)).Exec(ctx)
		_ = db.Tenant.DeleteOneID(tid).Exec(ctx)
	})
	contact, other := uuid.New(), uuid.New()
	dm := func(entity uuid.UUID, vera string) *ent.Activity {
		meta := map[string]any{"platform": "facebook"}
		if vera != "" {
			meta["vera"] = vera
		}
		a, err := db.Activity.Create().SetTenantID(tid).SetEntityType("contact").SetEntityID(entity).
			SetActivityType("dm").SetDirection("inbound").SetMetadata(meta).Save(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	dm(contact, "answered")
	dm(contact, "handed off")
	dm(contact, "")                // waited for a person
	dm(other, "answered")          // another conversation
	now := dm(contact, "answered") // the item itself is not counted
	if got := veraDMAnswers(ctx, db, now); got != 2 {
		t.Fatalf("veraDMAnswers = %d, want 2", got)
	}
}
