package worker

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	sharedcache "github.com/Bengo-Hub/cache"
	"github.com/google/uuid"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/activity"
	"github.com/bengobox/marketflow-api/internal/ent/agentrun"
	"github.com/bengobox/marketflow-api/internal/ent/deal"
	"github.com/bengobox/marketflow-api/internal/ent/nurtureenrollment"
	"github.com/bengobox/marketflow-api/internal/ent/nurturesequence"
	"github.com/bengobox/marketflow-api/internal/ent/pipeline"
	"github.com/bengobox/marketflow-api/internal/ent/pipelinestage"
	"github.com/bengobox/marketflow-api/internal/ent/serviceconfig"
	"github.com/bengobox/marketflow-api/internal/ent/task"
	"github.com/bengobox/marketflow-api/internal/modules/leads"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
)

// settledMsg is a message that notes how it was settled.
type settledMsg struct {
	jetstream.Msg
	data      []byte
	delivered uint64
	settled   []string
	delay     time.Duration
}

func (m *settledMsg) Data() []byte         { return m.data }
func (m *settledMsg) Subject() string      { return "test.subject" }
func (m *settledMsg) Headers() nats.Header { return nil }
func (m *settledMsg) InProgress() error    { return nil }
func (m *settledMsg) Ack() error           { m.settled = append(m.settled, "ack"); return nil }
func (m *settledMsg) Term() error          { m.settled = append(m.settled, "term"); return nil }
func (m *settledMsg) NakWithDelay(d time.Duration) error {
	m.settled, m.delay = append(m.settled, "retry"), d
	return nil
}
func (m *settledMsg) Metadata() (*jetstream.MsgMetadata, error) {
	return &jetstream.MsgMetadata{NumDelivered: max(m.delivered, 1)}, nil
}

// stubHandler runs fn and counts the messages given up on.
type stubHandler struct {
	name  string
	fn    func(context.Context, jetstream.Msg) error
	final int
}

func (h *stubHandler) Subject() string { return "test.subject" }
func (h *stubHandler) Durable() string { return h.name }
func (h *stubHandler) Handle(ctx context.Context, msg jetstream.Msg) error {
	return h.fn(ctx, msg)
}
func (h *stubHandler) OnFinalFailure(context.Context, jetstream.Msg) { h.final++ }

func TestDeliverSettlesEachMessageOnce(t *testing.T) {
	fail := func(context.Context, jetstream.Msg) error { return errors.New("database is away") }
	crash := func(context.Context, jetstream.Msg) error { panic("nil map") }
	for name, tc := range map[string]struct {
		fn        func(context.Context, jetstream.Msg) error
		delivered uint64
		want      string
		final     int
	}{
		"done":                 {func(context.Context, jetstream.Msg) error { return nil }, 1, "ack", 0},
		"failed":               {fail, 1, "retry", 0},
		"crashed":              {crash, 2, "retry", 0},
		"failed for good":      {fail, consumerMaxDeliver, "term", 1},
		"crashed for good":     {crash, consumerMaxDeliver, "term", 1},
		"dropped by a handler": {func(_ context.Context, m jetstream.Msg) error { return dropPoison(zap.NewNop(), m, "bad", nil) }, 1, "term", 0},
	} {
		r := &Registry{logger: zap.NewNop()}
		h := &stubHandler{name: "one", fn: tc.fn}
		m := &settledMsg{delivered: tc.delivered}
		r.deliver(context.Background(), h, m)
		if len(m.settled) != 1 || m.settled[0] != tc.want || h.final != tc.final {
			t.Errorf("%s: settled %v (want %s once), final failures %d", name, m.settled, tc.want, h.final)
		}
		if tc.want == "retry" {
			base := retryDelay(tc.delivered)
			if m.delay < base*8/10 || m.delay > base*12/10 {
				t.Errorf("%s: retried after %v, want about %v", name, m.delay, base)
			}
		}
		if got := r.Health(time.Now()); got.Running != 1 || len(got.Stuck) != 0 {
			t.Errorf("%s: consumer still busy after the message: %+v", name, got)
		}
	}
}

// fakeConsume is a running consumer whose Drain ends it, or never does when stuck.
type fakeConsume struct {
	closed chan struct{}
	stuck  bool
}

func (c *fakeConsume) Stop() { close(c.closed) }
func (c *fakeConsume) Drain() {
	if !c.stuck {
		close(c.closed)
	}
}
func (c *fakeConsume) Closed() <-chan struct{} { return c.closed }

func TestDrainNamesOnlyTheBusyConsumers(t *testing.T) {
	r := &Registry{logger: zap.NewNop()}
	add := func(name string, stuck, down bool) {
		r.consumers.with(name, func(st *consumerState) {
			st.cc, st.down = &fakeConsume{closed: make(chan struct{}), stuck: stuck}, down
		})
	}
	add("quick", false, false)
	add("slow", true, false)
	add("dropped", true, true) // the server ended it before: nothing to wait for
	start := time.Now()
	if busy := r.Drain(50 * time.Millisecond); !slices.Equal(busy, []string{"slow"}) {
		t.Fatalf("busy = %v, want slow only", busy)
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Fatalf("drain took %v", took)
	}
	if !r.consumers.isDraining() {
		t.Fatal("a draining registry must not make a consumer again")
	}
}

func TestWorkerHealthFailsOnlyForWhatARestartRepairs(t *testing.T) {
	state, consumers := nats.CONNECTED, ConsumerHealth{Running: 3}
	h := HealthHandler(HealthSources{
		NATS:      func() nats.Status { return state },
		Consumers: func(time.Time) ConsumerHealth { return consumers },
		Jobs: func() []sharedcache.JobStatus {
			return []sharedcache.JobStatus{{Name: "a", Running: true}, {Name: "b", Running: true, Restarts: 2}}
		},
		StartedAt: time.Now(),
	})
	get := func() (int, workerHealth) {
		w := httptest.NewRecorder()
		h(w, httptest.NewRequest(http.MethodGet, "/healthz", nil))
		var out workerHealth
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return w.Code, out
	}
	if code, out := get(); code != 200 || out.Status != "ok" || out.Jobs != 2 || len(out.Restarted) != 1 {
		t.Fatalf("healthy worker: %d %+v", code, out)
	}
	state = nats.RECONNECTING
	if code, out := get(); code != 200 || out.Status != "degraded" {
		t.Fatalf("a NATS outage repairs itself, so the pod stays: %d %+v", code, out)
	}
	state, consumers = nats.CONNECTED, ConsumerHealth{Running: 2, Down: []string{"x"}}
	if code, out := get(); code != 200 || out.Status != "degraded" {
		t.Fatalf("a consumer being made again: %d %+v", code, out)
	}
	consumers = ConsumerHealth{Running: 2, Stuck: []string{"x"}}
	if code, out := get(); code != 503 || out.Status != "unhealthy" {
		t.Fatalf("a handler that never came back: %d %+v", code, out)
	}
	state, consumers = nats.CLOSED, ConsumerHealth{Running: 3}
	if code, _ := get(); code != 503 {
		t.Fatalf("a closed connection never comes back: %d", code)
	}
}

func TestStuckConsumerIsReported(t *testing.T) {
	r := &Registry{logger: zap.NewNop()}
	now := time.Now()
	r.consumers.with("slow", func(st *consumerState) { st.busySince = now.Add(-consumerHandleLimit) })
	r.consumers.with("stuck", func(st *consumerState) { st.busySince = now.Add(-consumerStuckAfter - time.Second) })
	got := r.Health(now)
	if got.Running != 1 || !slices.Equal(got.Stuck, []string{"stuck"}) {
		t.Fatalf("health = %+v", got)
	}
}

func TestUntilOKRetriesThenGivesUp(t *testing.T) {
	tries, warned := 0, 0
	err := untilOK(context.Background(), 5*time.Second, time.Millisecond, func(context.Context) error {
		if tries++; tries < 3 {
			return errors.New("starting up")
		}
		return nil
	}, func(error, time.Duration) { warned++ })
	if err != nil || tries != 3 || warned != 2 {
		t.Fatalf("err %v after %d tries, %d warnings", err, tries, warned)
	}
	start := time.Now()
	err = untilOK(context.Background(), 30*time.Millisecond, 5*time.Millisecond,
		func(context.Context) error { return errors.New("no route") }, func(error, time.Duration) {})
	if err == nil || err.Error() != "no route" {
		t.Fatalf("gives up with the last error, got %v", err)
	}
	if time.Since(start) > 5*time.Second {
		t.Fatal("did not stop at its limit")
	}
}

func TestTruncateStrKeepsWholeCharacters(t *testing.T) {
	got := truncateStr(strings.Repeat("a", 9)+"é and more", 10)
	if !utf8.ValidString(got) || got != strings.Repeat("a", 9)+"..." {
		t.Fatalf("cut to %q", got)
	}
	if truncateStr("short", 10) != "short" {
		t.Fatal("a short text stays as it is")
	}
}

func TestQualifiedLeadEntersItsOwnSequenceOnce(t *testing.T) {
	db := openWorkerTestDB(t)
	ctx := context.Background()
	tid := seedTenant(t, db, "qualified")
	t.Cleanup(func() {
		_, _ = db.NurtureEnrollment.Delete().Where(nurtureenrollment.TenantID(tid)).Exec(ctx)
		_, _ = db.NurtureSequence.Delete().Where(nurturesequence.TenantID(tid)).Exec(ctx)
	})
	newLead := func(status string) uuid.UUID {
		return db.Lead.Create().SetTenantID(tid).SetSource("website").SetLeadType("customer").SetStatus(status).SetScore(80).SaveX(ctx).ID
	}
	kicks := 0
	h := &LeadQualifiedHandler{db: db, logger: zap.NewNop(), kick: func() { kicks++ }}
	send := func(lid uuid.UUID) {
		t.Helper()
		raw := envelope(t, tid, lid, map[string]any{"tenant_id": tid.String(), "lead_id": lid.String(), "score": 80})
		if err := h.Handle(ctx, &settledMsg{data: raw}); err != nil {
			t.Fatal(err)
		}
	}
	enrolments := func(lid uuid.UUID) int {
		return db.NurtureEnrollment.Query().Where(nurtureenrollment.TenantID(tid), nurtureenrollment.LeadID(lid)).CountX(ctx)
	}

	first := newLead("new")
	db.NurtureSequence.Create().SetTenantID(tid).SetName("Welcome").SetTriggerEvent("lead.created").
		SetActive(true).SetSteps([]map[string]any{}).SaveX(ctx)
	send(first)
	if enrolments(first) != 0 {
		t.Fatal("a business without a qualified sequence sends nothing")
	}

	seq := db.NurtureSequence.Create().SetTenantID(tid).SetName("Ready to buy").SetTriggerEvent(QualifiedTrigger).
		SetActive(true).SetSteps([]map[string]any{}).SaveX(ctx)
	send(first)
	send(first)
	if enrolments(first) != 1 || kicks != 1 {
		t.Fatalf("enrolled %d times, %d kicks; want one of each", enrolments(first), kicks)
	}
	if got := db.NurtureSequence.GetX(ctx, seq.ID); got.TotalEnrolled != 1 {
		t.Fatalf("sequence counts %d enrolments", got.TotalEnrolled)
	}
	for _, status := range []string{"converted", "lost"} {
		if lid := newLead(status); true {
			send(lid)
			if enrolments(lid) != 0 {
				t.Fatalf("a %s lead was enrolled", status)
			}
		}
	}

	bad := &settledMsg{data: []byte(`{"lead_id":"x"}`)}
	if err := h.Handle(ctx, bad); !errors.Is(err, errPoisonDropped) || !slices.Equal(bad.settled, []string{"term"}) {
		t.Fatalf("an unreadable event is dropped: %v %v", err, bad.settled)
	}
}

func TestAgentRunReaperEndsOnlyDeadRuns(t *testing.T) {
	db := openWorkerTestDB(t)
	ctx := context.Background()
	tid := seedTenant(t, db, "reaper")
	agent := db.CustomAgent.Create().SetTenantID(tid).SetName("Follow-up drafter").SetIsActive(true).SaveX(ctx)
	now := time.Now()
	run := func(status string, asked time.Duration, trace map[string]any) uuid.UUID {
		return db.AgentRun.Create().SetTenantID(tid).SetCustomAgentID(agent.ID).SetTriggeredBy("manual").
			SetStatus(status).SetStartedAt(now.Add(-asked)).SetTrace(trace).SaveX(ctx).ID
	}
	claimed := func(ago time.Duration) map[string]any {
		return map[string]any{claimedAtKey: now.Add(-ago).UTC().Format(time.RFC3339)}
	}
	cutOff := run("running", 2*time.Hour, claimed(2*time.Hour))
	old := run("running", 2*time.Hour, map[string]any{}) // from before runs noted when they were claimed
	waited := run("running", 3*time.Hour, claimed(time.Minute))
	fresh := run("running", time.Minute, claimed(time.Minute))
	lost := run("pending", 25*time.Hour, map[string]any{})
	queued := run("pending", time.Hour, map[string]any{})
	done := run("completed", 48*time.Hour, map[string]any{})

	r := NewAgentRunReaper(db, zap.NewNop())
	if _, err := r.reap(ctx); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[uuid.UUID]string{cutOff: "failed", old: "failed", lost: "failed",
		waited: "running", fresh: "running", queued: "pending", done: "completed"} {
		got := db.AgentRun.Query().Where(agentrun.ID(id)).OnlyX(ctx)
		if got.Status != want {
			t.Errorf("run is %s, want %s (%v)", got.Status, want, got.Trace)
		}
		if want == "failed" && (got.FinishedAt == nil || got.ErrorMessage == nil || !strings.Contains(*got.ErrorMessage, "run the agent again")) {
			t.Errorf("an ended run says what to do: %+v", got)
		}
	}
}

func TestCRMFollowUpsMakesOneTaskPerQuietRecord(t *testing.T) {
	db := openWorkerTestDB(t)
	ctx := context.Background()
	tid := seedTenant(t, db, "followups")
	t.Cleanup(func() {
		_, _ = db.Task.Delete().Where(task.TenantID(tid)).Exec(ctx)
		_, _ = db.Activity.Delete().Where(activity.TenantID(tid)).Exec(ctx)
		_, _ = db.Deal.Delete().Where(deal.TenantID(tid)).Exec(ctx)
		_, _ = db.PipelineStage.Delete().Where(pipelinestage.TenantID(tid)).Exec(ctx)
		_, _ = db.Pipeline.Delete().Where(pipeline.TenantID(tid)).Exec(ctx)
		_, _ = db.ServiceConfig.Delete().Where(serviceconfig.TenantID(tid)).Exec(ctx)
	})
	tn := db.Tenant.GetX(ctx, tid)
	// Nine in the morning in the tenant's own time zone, today.
	local := time.Now().In(zoneOf(tn))
	now := time.Date(local.Year(), local.Month(), local.Day(), 9, 0, 0, 0, local.Location())
	const day = 24 * time.Hour
	mk := func(name, status string, score int, quiet time.Duration) *ent.Lead {
		return db.Lead.Create().SetTenantID(tid).SetSource("website").SetLeadType("customer").SetFirstName(name).
			SetStatus(status).SetScore(score).SetUpdatedAt(now.Add(-quiet)).SaveX(ctx)
	}
	owner := uuid.New()
	hot := mk("Hot", "qualified", 85, 10*day)
	db.Lead.UpdateOne(hot).SetOwnerUserID(owner).SetUpdatedAt(hot.UpdatedAt).ExecX(ctx)
	warm := mk("Warm", "contacted", 40, 10*day)
	mk("Fresh", "new", 90, 2*day)
	mk("Ancient", "new", 90, 200*day)
	mk("Lost", "lost", 90, 10*day)
	called := mk("Called", "contacted", 60, 10*day)
	db.Activity.Create().SetTenantID(tid).SetEntityType("lead").SetEntityID(called.ID).SetActivityType("call").
		SetPerformedAt(now.Add(-day)).SaveX(ctx)
	planned := mk("Planned", "contacted", 60, 10*day)
	db.Task.Create().SetTenantID(tid).SetEntityType("lead").SetEntityID(planned.ID).SetTitle("Send the quote").
		SetCreatedAt(now.Add(-30 * day)).SaveX(ctx)
	withDeal := mk("With deal", "qualified", 95, 20*day)

	pl := db.Pipeline.Create().SetTenantID(tid).SetName("Sales").SaveX(ctx)
	st := db.PipelineStage.Create().SetTenantID(tid).SetPipelineID(pl.ID).SetName("Quote").SaveX(ctx)
	quietDeal := db.Deal.Create().SetTenantID(tid).SetPipelineID(pl.ID).SetStageID(st.ID).SetTitle("POS for 3 shops").
		SetLeadID(withDeal.ID).SetValue(90000).SetCurrency("KES").SetUpdatedAt(now.Add(-20 * day)).SaveX(ctx)
	db.Deal.Create().SetTenantID(tid).SetPipelineID(pl.ID).SetStageID(st.ID).SetTitle("Moving").SetUpdatedAt(now.Add(-3 * day)).SaveX(ctx)

	j := NewCRMFollowUps(db, zap.NewNop())
	claims := map[string]bool{}
	j.claim = func(_ context.Context, key string, _ time.Duration) bool {
		if claims[key] {
			return false
		}
		claims[key] = true
		return true
	}
	at := now
	j.nowFn = func() time.Time { return at }

	at = now.Add(-5 * time.Hour)
	if n, err := j.forTenant(ctx, tn); n != 0 || err != nil || len(claims) != 0 {
		t.Fatalf("nothing at four in the morning: %d %v %v", n, err, claims)
	}
	at = now
	if n, err := j.forTenant(ctx, tn); n != 3 || err != nil {
		t.Fatalf("made %d tasks (%v), want the quiet deal and the two quiet leads", n, err)
	}
	if n, _ := j.forTenant(ctx, tn); n != 0 {
		t.Fatalf("a second look the same day made %d more", n)
	}
	got := map[uuid.UUID]*ent.Task{}
	for _, tk := range db.Task.Query().Where(task.TenantID(tid), task.EntityIDNEQ(planned.ID)).AllX(ctx) {
		got[tk.EntityID] = tk
	}
	if len(got) != 3 || got[quietDeal.ID] == nil || got[hot.ID] == nil || got[warm.ID] == nil {
		t.Fatalf("tasks for the wrong records: %+v", got)
	}
	if tk := got[quietDeal.ID]; tk.Priority != "high" || !strings.Contains(*tk.Description, "KES 90000") || tk.DueAt == nil {
		t.Fatalf("deal task = %+v", tk)
	}
	if tk := got[hot.ID]; tk.Title != "Follow up with Hot" || tk.Priority != "high" || tk.AssignedToUserID == nil || *tk.AssignedToUserID != owner {
		t.Fatalf("lead task = %+v", tk)
	}
	if got[warm.ID].Priority != "normal" {
		t.Fatalf("a contacted lead's task = %+v", got[warm.ID])
	}

	// The next day the open tasks are still there, so nothing is asked twice.
	at = now.Add(day)
	if n, err := j.forTenant(ctx, tn); n != 0 || err != nil {
		t.Fatalf("made %d tasks again (%v)", n, err)
	}
	// A task done a while ago lets a record that is quiet again have a new one, within the day's limit.
	db.Task.Update().Where(task.TenantID(tid)).SetStatus("done").ExecX(ctx)
	if err := svcconfig.SetTenant(ctx, db, tid, KeyFollowUpPerDay, "1", "test"); err != nil {
		t.Fatal(err)
	}
	at = now.Add(30 * day)
	if n, err := j.forTenant(ctx, tn); n != 1 || err != nil {
		t.Fatalf("made %d tasks (%v), want the day's limit of 1", n, err)
	}
	if err := svcconfig.SetTenant(ctx, db, tid, KeyFollowUps, "off", "test"); err != nil {
		t.Fatal(err)
	}
	at = now.Add(31 * day)
	if n, err := j.forTenant(ctx, tn); n != 0 || err != nil {
		t.Fatalf("switched off, made %d (%v)", n, err)
	}
}

// The qualified event reaches the consumers in the shared envelope, with the ids they read.
func TestQualifiedEventIsReadableByItsConsumers(t *testing.T) {
	tid, lid := uuid.New(), uuid.New()
	raw := envelope(t, tid, lid, map[string]any{"tenant_id": tid.String(), "lead_id": lid.String(), "score": 71})
	var ev leads.LeadQualifiedPayload
	if err := json.Unmarshal(eventBody(raw), &ev); err != nil || ev.TenantID != tid.String() || ev.LeadID != lid.String() || ev.Score != 71 {
		t.Fatalf("read %+v (%v)", ev, err)
	}
}
