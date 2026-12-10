package worker

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/activity"
	"github.com/bengobox/marketflow-api/internal/integrations/tiktok"
)

// New comments come into the inbox once; the account's own, hidden and older ones are skipped,
// videos past the window are not read, and the read mark moves to the newest comment while
// other metadata (the token expiry) stays. It reads the one account, not Tick, because the shared
// test database keeps other runs' accounts.
func TestTikTokCommentsIntoTheInbox(t *testing.T) {
	db := openWorkerTestDB(t)
	ctx := context.Background()
	tid := uuid.New()
	db.Tenant.Create().SetID(tid).SetName("TT " + tid.String()).SetSlug("tt-" + tid.String()).SaveX(ctx)
	openID := "oid-" + tid.String()[:8]
	since := time.Now().Add(-time.Hour).UTC().Truncate(time.Second)
	acc := db.ConnectedAccount.Create().SetTenantID(tid).SetPlatform("tiktok").SetAccountType(tiktok.AccountBusiness).
		SetExternalID(openID).SetDisplayName("Codevertex").SetTokenCiphertext("x").SetStatus("active").
		SetMetadata(map[string]any{ttPolledKey: since.Format(time.RFC3339), "access_expires_at": "2099-01-01T00:00:00Z"}).SaveX(ctx)

	now := time.Now().UTC().Truncate(time.Second)
	read := map[string]int{}
	tc := NewTikTokComments(db, nil, zap.NewNop())
	tc.now = func() time.Time { return now }
	tc.token = func(context.Context, *ent.ConnectedAccount) (string, error) { return "tok", nil }
	tc.videos = func(_ context.Context, tok, biz string, max int) ([]tiktok.AccountVideo, error) {
		if tok != "tok" || biz != openID || max != 10 {
			t.Fatalf("videos: %q %q %d", tok, biz, max)
		}
		return []tiktok.AccountVideo{{ID: "v1", CreatedAt: now.Add(-48 * time.Hour)}, {ID: "v-old", CreatedAt: now.Add(-60 * 24 * time.Hour)}}, nil
	}
	tc.comments = func(_ context.Context, _, _, video, _ string) ([]tiktok.AccountComment, string, error) {
		read[video]++
		return []tiktok.AccountComment{
			{ID: "c4-" + openID, VideoID: video, UserID: "u1", DisplayName: "Amina", Text: "How much is the class?", CreatedAt: now},
			{ID: "c3-" + openID, VideoID: video, UserID: openID, Text: "Thanks!", Owner: true, CreatedAt: now.Add(-time.Minute)},
			{ID: "c2-" + openID, VideoID: video, UserID: "u2", Username: "spam", Text: "spam", Hidden: true, CreatedAt: now.Add(-2 * time.Minute)},
			{ID: "c1-" + openID, VideoID: video, UserID: "u3", Text: "seen", CreatedAt: since.Add(-time.Minute)},
		}, "30", nil
	}
	if n := tc.account(ctx, acc, 10, 1); n != 1 {
		t.Fatalf("stored %d, want 1 (Amina's comment only)", n)
	}
	if read["v1"] != 1 || read["v-old"] != 0 {
		t.Fatalf("reads %v: one page of v1, none of the old video", read)
	}
	got := db.Activity.Query().Where(activity.TenantID(tid), activity.ActivityType("comment")).AllX(ctx)
	if len(got) != 1 || got[0].Metadata["platform"] != "tiktok" || got[0].Metadata["sender_name"] != "Amina" || got[0].Metadata["post_id"] != "v1" {
		t.Fatalf("inbox item: %+v", got)
	}
	md := db.ConnectedAccount.GetX(ctx, acc.ID).Metadata
	if md[ttPolledKey] != now.Format(time.RFC3339) || md["access_expires_at"] != "2099-01-01T00:00:00Z" {
		t.Fatalf("metadata after the read: %v", md)
	}
	acc = db.ConnectedAccount.GetX(ctx, acc.ID)
	if n := tc.account(ctx, acc, 10, 1); n != 0 {
		t.Fatalf("a second read stored %d", n)
	}
}
