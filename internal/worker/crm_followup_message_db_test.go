package worker

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/activity"
	"github.com/bengobox/marketflow-api/internal/ent/contact"
	"github.com/bengobox/marketflow-api/internal/ent/customagent"
	"github.com/bengobox/marketflow-api/internal/ent/deal"
	"github.com/bengobox/marketflow-api/internal/ent/pipeline"
	"github.com/bengobox/marketflow-api/internal/ent/pipelinestage"
	"github.com/bengobox/marketflow-api/internal/ent/serviceconfig"
	"github.com/bengobox/marketflow-api/internal/ent/task"
	"github.com/bengobox/marketflow-api/internal/modules/contacts"
	"github.com/bengobox/marketflow-api/internal/modules/marketingos"
	"github.com/bengobox/marketflow-api/internal/platform/fieldsuggest"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
)

// Each follow-up task carries a message written from the person's own chat. A person who opted out,
// words that fail the checks, a writer that is down, a Sales Rep the owner switched off and the
// setting all leave the task without one, never without the task.
func TestFollowUpTasksCarryAMessage(t *testing.T) {
	db := openWorkerTestDB(t)
	ctx := context.Background()
	tid := seedTenant(t, db, "followupmsg")
	t.Cleanup(func() {
		_, _ = db.Task.Delete().Where(task.TenantID(tid)).Exec(ctx)
		_, _ = db.Activity.Delete().Where(activity.TenantID(tid)).Exec(ctx)
		_, _ = db.Deal.Delete().Where(deal.TenantID(tid)).Exec(ctx)
		_, _ = db.PipelineStage.Delete().Where(pipelinestage.TenantID(tid)).Exec(ctx)
		_, _ = db.Pipeline.Delete().Where(pipeline.TenantID(tid)).Exec(ctx)
		_, _ = db.Contact.Delete().Where(contact.TenantID(tid)).Exec(ctx)
		_, _ = db.CustomAgent.Delete().Where(customagent.TenantID(tid)).Exec(ctx)
		_, _ = db.ServiceConfig.Delete().Where(serviceconfig.TenantID(tid)).Exec(ctx)
	})
	tn := db.Tenant.GetX(ctx, tid)
	local := time.Now().In(zoneOf(tn))
	now := time.Date(local.Year(), local.Month(), local.Day(), 9, 0, 0, 0, local.Location())
	old := now.Add(-20 * 24 * time.Hour)

	mk := func(name, phone string, score int) *ent.Lead {
		return db.Lead.Create().SetTenantID(tid).SetSource("website").SetLeadType("customer").SetFirstName(name).SetPhone(phone).
			SetInterest("aloe_vera_gel").SetStatus("contacted").SetScore(score).SetUpdatedAt(old).SaveX(ctx)
	}
	amina := mk("Amina", "+254712000301", 80)
	for body, dir := range map[string]string{"Hi Amina, the gel is 1 litre.": "outbound", "Bei ni gani?": "inbound"} {
		db.Activity.Create().SetTenantID(tid).SetEntityType("lead").SetEntityID(amina.ID).SetActivityType("whatsapp").
			SetDirection(dir).SetBody(body).SetPerformedAt(old).ExecX(ctx)
	}
	refused := mk("Refused", "+254712000302", 70)
	stopped := mk("Stopped", "+254712000303", 60)
	db.Contact.Create().SetTenantID(tid).SetPhone("+254712000303").SetPhoneSubscriberDigits("712000303").
		SetMetadata(map[string]any{contacts.OptedOutKey: map[string]any{"phone": old.Format(time.RFC3339)}}).ExecX(ctx)
	pl := db.Pipeline.Create().SetTenantID(tid).SetName("Sales").SaveX(ctx)
	st := db.PipelineStage.Create().SetTenantID(tid).SetPipelineID(pl.ID).SetName("Quote").SaveX(ctx)
	buyer := db.Contact.Create().SetTenantID(tid).SetPhone("+254712000304").SetFirstName("Baraka").SaveX(ctx)
	quote := db.Deal.Create().SetTenantID(tid).SetPipelineID(pl.ID).SetStageID(st.ID).SetTitle("POS for 3 shops").SetContactID(buyer.ID).
		SetValue(90000).SetCurrency("KES").SetUpdatedAt(old).SaveX(ctx)

	asked := map[string]map[string]string{}
	down := false
	ai := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Field string            `json:"field"`
			Form  map[string]string `json:"form"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		name := req.Form["first_name"]
		asked[name] = req.Form
		switch {
		case req.Field != followUpMessageField:
			http.Error(w, "unknown field", http.StatusBadRequest)
		case down:
			http.Error(w, "down", http.StatusBadGateway)
		case name == "Refused":
			http.Error(w, "blocked", http.StatusUnprocessableEntity)
		default:
			_ = json.NewEncoder(w).Encode(map[string]string{"text": "Habari " + name + ", shall I keep one for you?"})
		}
	}))
	defer ai.Close()

	j := NewCRMFollowUps(db, zap.NewNop()).
		WithWriter(&fieldsuggest.Client{URL: ai.URL, Key: "k", Sleep: func(context.Context, time.Duration) {}})
	j.claim = func(context.Context, string, time.Duration) bool { return true }
	j.nowFn = func() time.Time { return now }
	// run makes the tasks afresh and returns each record's notes.
	run := func(want int) map[uuid.UUID]string {
		t.Helper()
		db.Task.Delete().Where(task.TenantID(tid)).ExecX(ctx)
		clear(asked)
		if n, err := j.forTenant(ctx, tn); n != want || err != nil {
			t.Fatalf("made %d tasks (%v), want %d", n, err, want)
		}
		notes := map[uuid.UUID]string{}
		for _, tk := range db.Task.Query().Where(task.TenantID(tid)).AllX(ctx) {
			notes[tk.EntityID] = deref(tk.Description)
		}
		return notes
	}

	notes := run(4)
	if !strings.HasSuffix(notes[amina.ID], "\n\n"+messageHeading+"\nHabari Amina, shall I keep one for you?") || !strings.HasPrefix(notes[amina.ID], "No contact for 20 days.") {
		t.Fatalf("notes of a lead: %q", notes[amina.ID])
	}
	if f := asked["Amina"]; f["offer"] != "aloe vera gel" || f["last_reply"] != "Bei ni gani?" || f["last_message"] != "Hi Amina, the gel is 1 litre." {
		t.Fatalf("the writer was told %v", f)
	}
	for k, v := range asked["Amina"] {
		if strings.Contains(v, "712000301") {
			t.Fatalf("%s carries the lead's number", k)
		}
	}
	if f := asked["Baraka"]; f["deal"] != "POS for 3 shops, KES 90000" || !strings.Contains(notes[quote.ID], "Habari Baraka") {
		t.Fatalf("deal: told %v, notes %q", f, notes[quote.ID])
	}
	if _, told := asked["Stopped"]; told || strings.Contains(notes[stopped.ID], messageHeading) || strings.Contains(notes[refused.ID], messageHeading) {
		t.Fatalf("a person who opted out, or refused words, got a message: %q %q", notes[stopped.ID], notes[refused.ID])
	}

	// A writer that is down is asked for one record only, and every task is still made.
	down = true
	if run(4); len(asked) != 1 || !j.writerDown {
		t.Fatalf("asked a broken writer for %d people", len(asked))
	}
	down, j.writerDown = false, false

	s := marketingos.NewService(db, nil, zap.NewNop())
	if _, err := s.UpsertTeamMember(ctx, tid, marketingos.MemberOverride{Key: salesRepKey, Disabled: true}); err != nil {
		t.Fatal(err)
	}
	if run(4); len(asked) != 0 {
		t.Fatal("the owner switched the Sales Rep off")
	}
	if _, err := s.UpsertTeamMember(ctx, tid, marketingos.MemberOverride{Key: salesRepKey}); err != nil {
		t.Fatal(err)
	}
	if err := svcconfig.SetTenant(ctx, db, tid, KeyFollowUpMessages, "off", "test"); err != nil {
		t.Fatal(err)
	}
	if run(4); len(asked) != 0 {
		t.Fatal("the messages are switched off")
	}
}
