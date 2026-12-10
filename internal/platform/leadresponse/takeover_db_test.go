package leadresponse

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent/lead"
	"github.com/bengobox/marketflow-api/internal/ent/nurtureenrollment"
	"github.com/bengobox/marketflow-api/internal/ent/nurturesequence"
)

// A person taking a lead over ends its follow-ups at once and silences the assistant; another
// tenant's lead and a lead already handed off keep what they have (owner, 10 December 2026).
func TestTeamTookOver(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	tid := uuid.New()
	if _, err := db.Tenant.Create().SetID(tid).SetName("Takeover " + tid.String()).SetSlug("takeover-" + tid.String()).Save(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = db.NurtureEnrollment.Delete().Where(nurtureenrollment.TenantID(tid)).Exec(ctx)
		_, _ = db.NurtureSequence.Delete().Where(nurturesequence.TenantID(tid)).Exec(ctx)
		_, _ = db.Lead.Delete().Where(lead.TenantID(tid)).Exec(ctx)
		_ = db.Tenant.DeleteOneID(tid).Exec(ctx)
	})
	seq, err := db.NurtureSequence.Create().SetTenantID(tid).SetName("Follow-up").SetTriggerEvent("lead.created").SetSteps([]map[string]any{}).Save(ctx)
	if err != nil {
		t.Fatal(err)
	}
	l, err := db.Lead.Create().SetTenantID(tid).SetSource("meta_ad").SetLeadType("customer").Save(ctx)
	if err != nil {
		t.Fatal(err)
	}
	next := time.Now().Add(time.Hour)
	e, err := db.NurtureEnrollment.Create().SetTenantID(tid).SetSequenceID(seq.ID).SetLeadID(l.ID).SetNextStepAt(next).Save(ctx)
	if err != nil {
		t.Fatal(err)
	}

	n, err := TeamTookOver(ctx, db, tid, l.ID, TakeoverStatus, time.Now())
	if err != nil || n != 1 {
		t.Fatalf("stopped %d, err %v", n, err)
	}
	got, _ := db.NurtureEnrollment.Get(ctx, e.ID)
	if got.Status != "cancelled" || got.ExitReason == nil || *got.ExitReason != ExitTeamTookOver || got.NextStepAt != nil {
		t.Fatalf("enrollment not stopped: %+v", got)
	}
	fresh, _ := db.Lead.Get(ctx, l.ID)
	at, _ := fresh.Metadata["sales_handoff_at"].(string)
	if at == "" || fresh.Metadata["sales_handoff_reason"] != TakeoverStatus {
		t.Fatalf("assistant not silenced: %v", fresh.Metadata)
	}

	// A second takeover keeps the first time and reason, and finds nothing more to stop.
	if n, err := TeamTookOver(ctx, db, tid, l.ID, TakeoverManual, time.Now().Add(time.Minute)); err != nil || n != 0 {
		t.Fatalf("second: %d %v", n, err)
	}
	again, _ := db.Lead.Get(ctx, l.ID)
	if again.Metadata["sales_handoff_at"] != at || again.Metadata["sales_handoff_reason"] != TakeoverStatus {
		t.Fatalf("first takeover overwritten: %v", again.Metadata)
	}

	// Another tenant cannot take this lead over.
	if _, err := TeamTookOver(ctx, db, uuid.New(), l.ID, TakeoverManual, time.Now()); err == nil {
		t.Fatal("a lead of another tenant must not be found")
	}
}
