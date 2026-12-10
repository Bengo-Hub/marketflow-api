package inbox

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/Bengo-Hub/pagination"
	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/activity"
	"github.com/bengobox/marketflow-api/internal/modules/leads"
	"github.com/google/uuid"
	"go.uber.org/zap"
)

func TestSentBy(t *testing.T) {
	ctx := context.Background()
	u := uuid.New()
	if got := sentBy(ctx, &u); got != "person" {
		t.Fatalf("person: %q", got)
	}
	if got := sentBy(WithHandler(ctx, "vera"), nil); got != "vera" {
		t.Fatalf("vera: %q", got)
	}
	if got := sentBy(WithHandler(ctx, ""), nil); got != "auto_reply" {
		t.Fatalf("hand-off: %q", got)
	}
	if got := sentBy(ctx, nil); got != "auto_reply" {
		t.Fatalf("auto: %q", got)
	}
}

func TestInboxListThreadsReplies(t *testing.T) {
	db := openDB(t)
	ctx := context.Background()
	tid := uuid.New()
	db.Tenant.Create().SetID(tid).SetName("Inbox T " + tid.String()).SetSlug("inbox-t-" + tid.String()).ExecX(ctx)
	t.Cleanup(func() { _, _ = db.Activity.Delete().Where(activity.TenantID(tid)).Exec(ctx) })
	now := time.Now().UTC().Truncate(time.Second)
	contact := uuid.New()
	in := db.Activity.Create().SetTenantID(tid).SetEntityType("contact").SetEntityID(contact).
		SetActivityType("comment").SetDirection("inbound").SetBody("Weekend classes?").SetSource("facebook").
		SetExternalRef(uuid.NewString()).SetPerformedAt(now.Add(-time.Hour)).
		SetMetadata(map[string]any{"platform": "facebook", "intent": "buyer_availability"}).SaveX(ctx)
	other := db.Activity.Create().SetTenantID(tid).SetEntityType("contact").SetEntityID(uuid.New()).
		SetActivityType("dm").SetDirection("inbound").SetBody("hello").SetSource("instagram").
		SetPerformedAt(now.Add(-30 * time.Minute)).SetMetadata(map[string]any{"platform": "instagram"}).SaveX(ctx)
	reply := func(kind, body string, at time.Time, meta map[string]any) *ent.Activity {
		meta["in_reply_to"] = in.ID.String()
		return db.Activity.Create().SetTenantID(tid).SetEntityType("contact").SetEntityID(contact).
			SetActivityType(kind).SetDirection("outbound").SetBody(body).SetPerformedAt(at).SetMetadata(meta).SaveX(ctx)
	}
	// Added out of order: the thread reads oldest first. The first has no sent_by (older row).
	reply("dm", "Sent you the timetable", now.Add(-40*time.Minute), map[string]any{"private_reply": true, "sent_by": "vera"})
	reply("comment", "Yes, Saturdays at 10", now.Add(-50*time.Minute), map[string]any{"auto": true})

	h := NewHandler(db, nil, leads.NewService(db, zap.NewNop()), NewGraph("http://unused"), zap.NewNop())
	rec := serve(h.List, http.MethodGet, "/", "", tid, nil)
	var page pagination.CursorResponse[Item]
	if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil || len(page.Data) != 2 {
		t.Fatalf("list: %s", rec.Body.String())
	}
	var got, none Item
	for _, it := range page.Data {
		switch it.ID {
		case in.ID.String():
			got = it
		case other.ID.String():
			none = it
		}
	}
	if len(none.Replies) != 0 {
		t.Fatalf("an unanswered item has no thread: %+v", none.Replies)
	}
	if len(got.Replies) != 2 {
		t.Fatalf("replies: %+v", got.Replies)
	}
	if r := got.Replies[0]; r.Text != "Yes, Saturdays at 10" || r.By != "auto_reply" || r.Private {
		t.Fatalf("first reply: %+v", r)
	}
	if r := got.Replies[1]; r.By != "vera" || !r.Private {
		t.Fatalf("second reply: %+v", r)
	}
}
