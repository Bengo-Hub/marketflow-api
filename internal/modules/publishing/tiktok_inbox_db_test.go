package publishing

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
)

// A post that waits in the person's TikTok app reads so in the calendar, needs our copy of the file
// no more, and can be cancelled. One TikTok is still working on cannot.
func TestInboxPostInTheStore(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	s := &EntStore{DB: db}
	h := &Handler{Store: s, Logger: zap.NewNop()}
	cancel := func(tid, id uuid.UUID) int {
		t.Helper()
		rc := chi.NewRouteContext()
		rc.URLParams.Add("id", id.String())
		r := httptest.NewRequest(http.MethodPost, "/", nil).WithContext(context.WithValue(ctx, chi.RouteCtxKey, rc))
		r.Header.Set("X-Tenant-ID", tid.String())
		w := httptest.NewRecorder()
		h.Cancel(w, r)
		return w.Code
	}

	working := seedJob(t, db, StatusProcessing, time.Now().UTC())
	if err := s.Save(ctx, &Job{ID: working.ID.String(), Status: StatusProcessing, ScheduledAt: time.Now().UTC(), State: UploadState{ExternalID: "p", Inbox: true}}); err != nil {
		t.Fatal(err)
	}
	row := db.PublishJob.GetX(ctx, working.ID)
	if WaitingInTikTok(row) || view(row).WaitingInTikTok {
		t.Fatal("not delivered yet")
	}
	if code := cancel(working.TenantID, working.ID); code != http.StatusConflict {
		t.Fatalf("still at TikTok: %d", code)
	}
	if _, err := s.load(ctx, row); err == nil {
		t.Fatal("an upload needs its file")
	}

	now := time.Now().UTC()
	if err := s.Save(ctx, &Job{ID: working.ID.String(), Status: StatusProcessing, ScheduledAt: now, State: UploadState{ExternalID: "p", Inbox: true, InboxSince: &now}}); err != nil {
		t.Fatal(err)
	}
	row = db.PublishJob.GetX(ctx, working.ID)
	if !WaitingInTikTok(row) || !view(row).WaitingInTikTok {
		t.Fatalf("delivered: %v", row.Metadata)
	}
	j, err := s.load(ctx, row)
	if err != nil || !j.WaitingInInbox() {
		t.Fatalf("the file is gone, the post is not: %+v %v", j, err)
	}
	if code := cancel(working.TenantID, working.ID); code != http.StatusOK || db.PublishJob.GetX(ctx, working.ID).Status != StatusCancelled {
		t.Fatalf("stop waiting: %d", code)
	}
}

// What TikTok answers about the audit is kept once and reported once for each change.
func TestTikTokAuditIsLearned(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	before := svcconfig.Value(ctx, db, uuid.Nil, KeyTikTokAudited)
	if before == "" {
		before = "false"
	}
	t.Cleanup(func() { _ = svcconfig.SetPlatform(ctx, db, KeyTikTokAudited, before, "") })
	if err := svcconfig.SetPlatform(ctx, db, KeyTikTokAudited, "true", "test"); err != nil {
		t.Fatal(err)
	}
	var told []bool
	tt := NewTikTokDirect("https://tiktok.example", "", false).WithAudited(db, func(_ context.Context, passed bool) { told = append(told, passed) })
	for _, passed := range []bool{true, false, false, true, true} {
		tt.Learned(ctx, passed)
		if TikTokAudited(ctx, db) != passed {
			t.Fatalf("not kept: %v", passed)
		}
	}
	if len(told) != 2 || told[0] || !told[1] {
		t.Fatalf("told %v, want refused and then passed", told)
	}
}
