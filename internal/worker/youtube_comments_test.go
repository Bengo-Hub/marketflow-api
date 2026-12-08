package worker

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/activity"
	"github.com/bengobox/marketflow-api/internal/modules/inbox"
)

// New comments come into the inbox once, the channel's own are skipped, older ones stop the read,
// and the read mark moves to the newest comment.
func TestYouTubeCommentsIntoTheInbox(t *testing.T) {
	db := openWorkerTestDB(t)
	ctx := context.Background()
	tid := uuid.New()
	db.Tenant.Create().SetID(tid).SetName("YT " + tid.String()).SetSlug("yt-" + tid.String()).SaveX(ctx)
	channel := "UC-" + tid.String()[:8]
	since := time.Now().Add(-time.Hour).UTC().Truncate(time.Second)
	acc := db.ConnectedAccount.Create().SetTenantID(tid).SetPlatform("google").SetAccountType("youtube_channel").
		SetExternalID(channel).SetDisplayName("Codevertex").SetTokenCiphertext("x").SetStatus("active").
		SetMetadata(map[string]any{ytPolledKey: since.Format(time.RFC3339)}).SaveX(ctx)

	now := time.Now().UTC().Truncate(time.Second)
	pages := 0
	y := NewYouTubeComments(db, nil, zap.NewNop())
	y.token = func(context.Context, *ent.ConnectedAccount) (string, error) { return "tok", nil }
	y.read = func(_ context.Context, tok, ch, page string) ([]inbox.YouTubeComment, string, error) {
		pages++
		if tok != "tok" || ch != channel {
			t.Fatalf("token %q channel %q", tok, ch)
		}
		return []inbox.YouTubeComment{
			{ID: "c3-" + channel, VideoID: "v1", AuthorChannelID: "UC-fan", AuthorName: "Jane", Text: "How much is the class?", At: now},
			{ID: "c2-" + channel, VideoID: "v1", AuthorChannelID: channel, AuthorName: "Codevertex", Text: "Thanks!", At: now.Add(-time.Minute)},
			{ID: "c1-" + channel, VideoID: "v1", AuthorChannelID: "UC-old", AuthorName: "Old", Text: "seen", At: since.Add(-time.Minute)},
		}, "next-page", nil
	}
	if n := y.channel(ctx, acc, 3); n != 1 {
		t.Fatalf("stored %d, want 1 (the fan's comment only)", n)
	}
	if pages != 1 {
		t.Fatalf("an older comment must stop the read, read %d pages", pages)
	}
	got := db.Activity.Query().Where(activity.TenantID(tid), activity.ActivityType("comment")).AllX(ctx)
	if len(got) != 1 || got[0].Metadata["platform"] != "youtube" || got[0].Metadata["sender_name"] != "Jane" || got[0].Metadata["post_id"] != "v1" {
		t.Fatalf("inbox item: %+v", got)
	}
	if mark := db.ConnectedAccount.GetX(ctx, acc.ID).Metadata[ytPolledKey]; mark != now.Format(time.RFC3339) {
		t.Fatalf("read mark %v, want %s", mark, now.Format(time.RFC3339))
	}
	// Read again: the same comment is not stored twice.
	acc = db.ConnectedAccount.GetX(ctx, acc.ID)
	if n := y.channel(ctx, acc, 3); n != 0 {
		t.Fatalf("a second read stored %d", n)
	}
}
