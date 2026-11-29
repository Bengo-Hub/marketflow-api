package worker

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent/activity"
)

// A lead outside any follow-up who writes to the tenant's own number goes on the timeline and moves
// from new to contacted, but the assistant does not answer them (owner 2026-11-29, Owen Paul).
func TestTenantInboundLogsAndMovesLead(t *testing.T) {
	db := openWorkerTestDB(t)
	ctx := context.Background()
	tid := seedTenant(t, db, "tenantinbound")
	other := seedTenant(t, db, "tenantinbound-other")
	suffix := fmt.Sprintf("7%08d", time.Now().UnixNano()%100000000)
	phone := "+254" + suffix
	l, err := db.Lead.Create().SetTenantID(tid).SetSource("website_contact").SetLeadType("customer").SetPhone(phone).
		SetFirstName("Owen").Save(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// The same person as another tenant's lead is never touched by this tenant's number.
	o, err := db.Lead.Create().SetTenantID(other).SetSource("website_contact").SetLeadType("customer").SetPhone(phone).Save(ctx)
	if err != nil {
		t.Fatal(err)
	}

	got, inFollowUp, err := tenantLead(ctx, db, tid, "254"+suffix, time.Now())
	if err != nil || got == nil || got.ID != l.ID || inFollowUp {
		t.Fatalf("tenant lead: %v %v %v", got, inFollowUp, err)
	}
	h := NewWhatsAppTenantInboundHandler(&WhatsAppAssistantHandler{db: db, http: http.DefaultClient, logger: zap.NewNop()})
	if err := h.process(ctx, tid, waInbound{From: "254" + suffix, WaMessageID: "tin-1", Text: "Hello, I sent a form"}); err != nil {
		t.Fatal(err)
	}
	after, _ := db.Lead.Get(ctx, l.ID)
	if after.Status != "contacted" || after.ContactedAt == nil {
		t.Fatalf("lead not moved to contacted: %s %v", after.Status, after.ContactedAt)
	}
	n, _ := db.Activity.Query().Where(activity.EntityID(l.ID), activity.ActivityType("whatsapp"), activity.Direction("inbound")).Count(ctx)
	if n != 1 {
		t.Fatalf("inbound activities: %d", n)
	}
	untouched, _ := db.Lead.Get(ctx, o.ID)
	if untouched.Status != "new" {
		t.Fatalf("another tenant's lead moved: %s", untouched.Status)
	}

	// A lead already past new is never stepped back.
	_ = db.Lead.UpdateOneID(l.ID).SetStatus("qualified").Exec(ctx)
	markLeadContacted(ctx, db, l.ID)
	if q, _ := db.Lead.Get(ctx, l.ID); q.Status != "qualified" {
		t.Fatalf("stepped back to %s", q.Status)
	}
}
