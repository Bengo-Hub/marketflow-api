package leads

import (
	"context"
	"database/sql"
	"os"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/google/uuid"
	_ "github.com/jackc/pgx/v5/stdlib"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/activity"
	"github.com/bengobox/marketflow-api/internal/ent/contact"
	"github.com/bengobox/marketflow-api/internal/ent/lead"
	"github.com/bengobox/marketflow-api/internal/ent/scheduledmeeting"
)

// A lead deleted for good takes its meetings (through the calendar remover), activities and
// tasks with it; its contact stays, unlinked. Another tenant's lead is not found.
func TestDeletePermanent(t *testing.T) {
	if os.Getenv("SKIP_POSTGRES_TESTS") != "" {
		t.Skip("SKIP_POSTGRES_TESTS set")
	}
	sqlDB, err := sql.Open("pgx", "postgres://postgres:postgres@localhost:5432/marketflow?sslmode=disable")
	if err != nil || sqlDB.Ping() != nil {
		t.Skip("local postgres unreachable")
	}
	db := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.Postgres, sqlDB)))
	t.Cleanup(func() { _ = db.Close() })
	ctx := context.Background()
	tid := uuid.New()
	db.Tenant.Create().SetID(tid).SetName("LP " + tid.String()).SetSlug("lp-" + tid.String()).ExecX(ctx)
	// Every cleanup is scoped to this test's own tenant.
	t.Cleanup(func() {
		_, _ = db.ScheduledMeeting.Delete().Where(scheduledmeeting.TenantID(tid)).Exec(ctx)
		_, _ = db.Activity.Delete().Where(activity.TenantID(tid)).Exec(ctx)
		_, _ = db.Contact.Delete().Where(contact.TenantID(tid)).Exec(ctx)
		_, _ = db.Lead.Delete().Where(lead.TenantID(tid)).Exec(ctx)
		_ = db.Tenant.DeleteOneID(tid).Exec(ctx)
	})
	l := db.Lead.Create().SetTenantID(tid).SetFirstName("Test").SetEmail("t@example.com").SetSource("booking").SaveX(ctx)
	m := db.ScheduledMeeting.Create().SetTenantID(tid).SetLeadID(l.ID).SetScheduledAt(time.Now().Add(24 * time.Hour)).SaveX(ctx)
	db.Activity.Create().SetTenantID(tid).SetEntityType("lead").SetEntityID(l.ID).SetActivityType("note").ExecX(ctx)
	c := db.Contact.Create().SetTenantID(tid).SetFirstName("Test").SetLeadID(l.ID).SaveX(ctx)

	var removed []uuid.UUID
	s := NewService(db, zap.NewNop()).WithMeetingRemover(func(ctx context.Context, tenantID, meetingID uuid.UUID) (string, error) {
		removed = append(removed, meetingID)
		return "", db.ScheduledMeeting.DeleteOneID(meetingID).Exec(ctx)
	})
	if _, err := s.DeletePermanent(ctx, uuid.New(), l.ID); !ent.IsNotFound(err) {
		t.Fatalf("another tenant: %v", err)
	}
	if w, err := s.DeletePermanent(ctx, tid, l.ID); err != nil || w != "" {
		t.Fatalf("delete: %v %q", err, w)
	}
	if len(removed) != 1 || removed[0] != m.ID {
		t.Fatalf("meetings removed = %v", removed)
	}
	if _, err := db.Lead.Get(ctx, l.ID); !ent.IsNotFound(err) {
		t.Fatalf("lead still there: %v", err)
	}
	if n := db.Activity.Query().Where(activity.TenantID(tid), activity.EntityID(l.ID)).CountX(ctx); n != 0 {
		t.Fatalf("activities left: %d", n)
	}
	if got := db.Contact.GetX(ctx, c.ID); got.LeadID != nil {
		t.Fatalf("contact still linked: %v", got.LeadID)
	}
}
