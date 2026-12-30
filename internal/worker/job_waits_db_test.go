package worker

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/activity"
	"github.com/bengobox/marketflow-api/internal/ent/chatsession"
	"github.com/bengobox/marketflow-api/internal/ent/knowledgebaseentry"
)

// An entry that cannot be embedded steps aside until its next try, keeps its place, and comes back
// at once when someone edits it.
func TestKBEmbedFailureStepsAside(t *testing.T) {
	db := openWorkerTestDB(t)
	ctx := context.Background()
	tid := seedTenant(t, db, "kbwait")
	t.Cleanup(func() { _, _ = db.KnowledgeBaseEntry.Delete().Where(knowledgebaseentry.TenantID(tid)).Exec(ctx) })
	now := time.Now().UTC().Truncate(time.Second)
	s := NewKBEmbedSweep(db, nil, zap.NewNop())
	s.now = func() time.Time { return now }
	add := func(title string, age time.Duration, meta map[string]any) *ent.KnowledgeBaseEntry {
		c := db.KnowledgeBaseEntry.Create().SetTenantID(tid).SetTitle(title).SetContent(title).SetUpdatedAt(now.Add(-age))
		if meta != nil {
			c.SetMetadata(meta)
		}
		return c.SaveX(ctx)
	}
	bad, good := add("bad", 2*time.Hour, map[string]any{"source": "portal"}), add("good", time.Hour, nil)
	titles := func() (out []string) {
		for _, e := range s.waiting().Where(knowledgebaseentry.TenantID(tid)).AllX(ctx) {
			out = append(out, e.Title)
		}
		return out
	}
	if got := titles(); len(got) != 2 || got[0] != "bad" {
		t.Fatalf("oldest first: %v", got)
	}
	s.wait(ctx, bad)
	if got := titles(); len(got) != 1 || got[0] != "good" {
		t.Fatalf("the failed entry still holds the queue: %v", got)
	}
	after := db.KnowledgeBaseEntry.GetX(ctx, bad.ID)
	if !after.UpdatedAt.Equal(bad.UpdatedAt) || after.Metadata["source"] != "portal" {
		t.Errorf("the entry lost its place or its notes: %v %v", after.UpdatedAt, after.Metadata)
	}
	now = now.Add(3 * time.Minute)
	if got := titles(); len(got) != 2 || got[0] != "bad" {
		t.Errorf("it comes back after its wait: %v", got)
	}
	s.wait(ctx, after)
	if m, _ := db.KnowledgeBaseEntry.GetX(ctx, bad.ID).Metadata[kbEmbedWaitKey].(map[string]any); m["tries"] != 2.0 {
		t.Errorf("second wait: %v", m)
	}
	db.KnowledgeBaseEntry.UpdateOneID(bad.ID).SetContent("mended").SetUpdatedAt(now.Add(time.Second)).ExecX(ctx)
	if got := titles(); len(got) != 2 || got[1] != "bad" {
		t.Errorf("an edited entry waits no longer: %v", got)
	}
	s.wait(ctx, db.KnowledgeBaseEntry.GetX(ctx, bad.ID))
	if m, _ := db.KnowledgeBaseEntry.GetX(ctx, bad.ID).Metadata[kbEmbedWaitKey].(map[string]any); m["tries"] != 1.0 {
		t.Errorf("an edit starts the tries afresh: %v", m)
	}
	_ = good
}

// While the AI is down a run stops after a few items, those wait for a later try, and nothing is
// given up.
func TestInboxTaggerWaitsWhileTheAIIsDown(t *testing.T) {
	db := openWorkerTestDB(t)
	ctx := context.Background()
	tid := seedTenant(t, db, "tagwait")
	t.Cleanup(func() { _, _ = db.Activity.Delete().Where(activity.TenantID(tid)).Exec(ctx) })
	asked := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		asked++
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	// Older than anything else waiting in the shared test database, so they come first.
	old := time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := range 5 {
		db.Activity.Create().SetTenantID(tid).SetEntityType("contact").SetEntityID(uuid.New()).
			SetActivityType("comment").SetDirection("inbound").SetBody("Bei gani?").SetSource("facebook").
			SetExternalRef("w-" + uuid.NewString()).SetPerformedAt(old.Add(time.Duration(i) * time.Minute)).
			SetMetadata(map[string]any{"platform": "facebook", "intent_status": "pending"}).ExecX(ctx)
	}
	tg := NewInboxTagger(db, srv.URL, "k", zap.NewNop())
	tg.batch = 5
	if _, err := tg.tick(ctx); err != nil {
		t.Fatal(err)
	}
	if asked != maxTagFailures {
		t.Errorf("a run asked %d times while the AI was down", asked)
	}
	waiting, untouched := 0, 0
	for _, a := range db.Activity.Query().Where(activity.TenantID(tid)).AllX(ctx) {
		if a.Metadata["intent_status"] != "pending" {
			t.Errorf("given up: %v", a.Metadata)
		}
		if a.Metadata[tagNextKey] != nil {
			waiting++
		} else {
			untouched++
		}
	}
	if waiting != maxTagFailures || untouched != 5-maxTagFailures {
		t.Errorf("waiting %d, untouched %d", waiting, untouched)
	}
	if first, last := tagWait(1), tagWait(maxTagAttempts-1); first > 2*time.Minute || last < 50*time.Minute || last > 75*time.Minute {
		t.Errorf("waits %s to %s", first, last)
	}
}

// Conversations already alerted or summarised take no place in the scan, and one that went on
// after its email is found again.
func TestChatJobsReadOnlyWhatIsWaiting(t *testing.T) {
	db := openWorkerTestDB(t)
	ctx := context.Background()
	tid := seedTenant(t, db, "chatscan")
	t.Cleanup(func() { _, _ = db.ChatSession.Delete().Where(chatsession.TenantID(tid)).Exec(ctx) })
	two := []map[string]any{{"role": "user", "content": "Hi"}, {"role": "assistant", "content": "Hello"}}
	four := append(two[:2:2], map[string]any{"role": "user", "content": "One more"}, map[string]any{"role": "assistant", "content": "Yes"})
	add := func(msgs []map[string]any, meta map[string]any) uuid.UUID {
		c := db.ChatSession.Create().SetTenantID(tid).SetMessageCount(len(msgs)).SetMessages(msgs).SetLastActivityAt(time.Now())
		if meta != nil {
			c.SetMetadata(meta)
		}
		return c.SaveX(ctx).ID
	}
	const at = "2026-12-29T10:00:00Z"
	fresh := add(two, nil)
	add(two, map[string]any{metaChatSummarySent: at, metaChatSummaryCount: 2})
	goneOn := add(four, map[string]any{metaChatSummarySent: at, metaChatSummaryCount: 2})
	add(four, map[string]any{metaChatSummarySent: "skipped", metaChatSummaryCount: 2})
	add(four, map[string]any{metaChatSummarySent: at}) // marked before the count was kept
	add(two, map[string]any{metaHandoffAt: at, metaHandoffAlerted: at, metaChatSummarySent: at, metaChatSummaryCount: 2})
	handed := add(two, map[string]any{metaHandoffAt: at, metaChatSummarySent: at, metaChatSummaryCount: 2})

	got := map[uuid.UUID]bool{}
	rows := db.ChatSession.Query().Where(chatsession.TenantID(tid), summaryWaiting).AllX(ctx)
	for _, s := range rows {
		got[s.ID] = true
		if _, due := summaryDue(s); !due {
			t.Errorf("read for a summary but not due: %v", s.Metadata)
		}
	}
	if len(rows) != 2 || !got[fresh] || !got[goneOn] {
		t.Errorf("summaries read %d conversations", len(rows))
	}
	hand := db.ChatSession.Query().Where(chatsession.TenantID(tid), handoffWaiting).AllX(ctx)
	if len(hand) != 1 || hand[0].ID != handed || !handoffDue(hand[0]) {
		t.Fatalf("hand-offs read %d conversations", len(hand))
	}
	(&ChatHandoffs{db: db, logger: zap.NewNop()}).mark(ctx, hand[0], at)
	if m := db.ChatSession.GetX(ctx, handed).Metadata; m[metaHandoffAlerted] != at || m[metaChatSummarySent] != at {
		t.Errorf("marking lost a note: %v", m)
	}
}
