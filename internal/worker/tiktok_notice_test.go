package worker

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/modules/publishing"
)

// TikTok takes no caption and no settings for a video in the inbox, so the email has every step and
// the caption to copy. A second look at the same delivery sends nothing new.
func TestTikTokInboxMail(t *testing.T) {
	db := openWorkerTestDB(t)
	tid := seedTenant(t, db, "ttinbox")
	seedTenantAdmin(t, db, tid, "owner@example.com")
	notif, sent := captureNotifications(t)
	now := time.Now().UTC()
	j := &publishing.Job{ID: uuid.NewString(), TenantID: tid.String(), AccountID: uuid.NewString(), Platform: publishing.TikTok,
		Status: publishing.StatusProcessing, State: publishing.UploadState{ExternalID: "v_inbox_1", InboxSince: &now},
		Post: publishing.Post{Caption: "Fresh start #aloe", AIGenerated: true, TikTok: &publishing.TikTokOptions{PrivacyLevel: "PUBLIC_TO_EVERYONE", BrandOrganic: true}}}
	NewPublishFailureNotice(db, notif, "https://app.example", zap.NewNop()).Waiting(context.Background(), j)
	got := sent()
	if len(got) != 1 {
		t.Fatalf("%d mails", len(got))
	}
	raw, _ := json.Marshal(got[0])
	for _, w := range []string{"press Post in TikTok", "Tap Inbox", "Fresh start #aloe", "AI-generated content", "Your brand", "tap Post", "/studio/calendar"} {
		if !strings.Contains(string(raw), w) {
			t.Errorf("the mail lacks %q: %s", w, raw)
		}
	}
	// Nothing to copy and nothing to declare leaves those steps out.
	text := tiktokInboxText(&publishing.Job{}, "Quin")
	if strings.Contains(text, "caption") || strings.Contains(text, "More options") || !strings.Contains(text, "signed in as Quin") || !strings.Contains(text, "3. Choose who can watch it") {
		t.Fatal(text)
	}
}

// A WhatsApp publish is answered when the only thing left is the person's own tap in TikTok.
func TestPublishSummaryWaitingInTikTok(t *testing.T) {
	row := &ent.PublishJob{Platform: publishing.TikTok, Status: publishing.StatusProcessing,
		Metadata: map[string]any{"upload": map[string]any{"inbox_since": "2027-01-02T07:00:00Z"}}}
	summary, lines, done := publishSummary([]*ent.PublishJob{row})
	if !done || summary != "TikTok waits for you" || len(lines) != 1 || !strings.Contains(lines[0], "press Post") {
		t.Fatalf("%q %v %v", summary, lines, done)
	}
	row.Metadata = nil
	if _, _, done := publishSummary([]*ent.PublishJob{row}); done {
		t.Fatal("a video TikTok still works on holds the message")
	}
}
