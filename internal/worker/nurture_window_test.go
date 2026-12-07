package worker

import (
	"context"
	"testing"

	"go.uber.org/zap"
)

// A WhatsApp step with no approved template is free-form, which Meta takes only inside the lead's
// own 24-hour window. Outside it a required step goes by email, an optional one is skipped, and
// every follow-up goes under leads/follow_up, never broadcast/message (owner, 7 December 2026).
func TestFreeFormWhatsAppStepNeedsTheWindow(t *testing.T) {
	db := openWorkerTestDB(t)
	ctx := context.Background()
	tid := seedTenant(t, db, "lr-window")
	cleanupNurture(t, db, tid)
	notif, sent := captureNotifications(t)
	h := &NurtureStepHandler{db: db, notif: notif, logger: zap.NewNop()}
	seq, err := db.NurtureSequence.Create().SetTenantID(tid).SetName("Free-form").SetTriggerEvent("lead.created").SetActive(true).
		SetSteps([]map[string]any{
			{"delay_hours": 0, "channel": "whatsapp", "optional": true, "body": "Any questions, {{first_name}}?"},
			{"delay_hours": 0, "channel": "whatsapp", "body": "Checking in, {{first_name}}."},
		}).Save(ctx)
	if err != nil {
		t.Fatal(err)
	}
	l, err := db.Lead.Create().SetTenantID(tid).SetSource("website").SetLeadType("customer").SetStatus("new").
		SetEmail("lead@example.com").SetPhone("+254712345678").SetMetadata(map[string]any{"whatsapp_consent": true}).Save(ctx)
	if err != nil {
		t.Fatal(err)
	}
	e, err := db.NurtureEnrollment.Create().SetTenantID(tid).SetSequenceID(seq.ID).SetLeadID(l.ID).
		SetCurrentStep(0).SetStatus("active").Save(ctx)
	if err != nil {
		t.Fatal(err)
	}
	run := func() {
		t.Helper()
		cur, _ := db.NurtureEnrollment.Get(ctx, e.ID)
		if err := h.Handle(ctx, stepEnvelope(cur)); err != nil {
			t.Fatal(err)
		}
	}

	run() // optional, window closed: skipped
	if n := len(sent()); n != 0 {
		t.Fatalf("optional free-form step outside the window sent %d messages", n)
	}
	run() // required, window closed: by email instead
	got := sent()
	if len(got) != 1 || got[0]["channel"] != "email" || got[0]["template"] != nurtureBodyTemplate {
		t.Fatalf("required free-form step outside the window: %v", got)
	}
}
