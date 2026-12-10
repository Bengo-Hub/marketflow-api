package inbox

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/integrations/tiktok"
)

// A TikTok comment is a moderation target, and reply, hide and delete send TikTok the business,
// video and comment ids the worker stored.
func TestTikTokCommentActions(t *testing.T) {
	ref := "c9"
	a := &ent.Activity{ActivityType: "comment", ExternalRef: &ref,
		Metadata: map[string]any{"platform": "tiktok", "account_id": "oid", "post_id": "v1"}}
	if p, id, err := moderationTarget(a); err != nil || p != "tiktok" || id != "c9" {
		t.Fatalf("moderation target: %q %q %v", p, id, err)
	}
	var bodies []map[string]string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var in map[string]string
		_ = json.Unmarshal(raw, &in)
		in["path"] = r.URL.Path
		bodies = append(bodies, in)
		_, _ = w.Write([]byte(`{"code":0,"data":{"comment_id":"r1"}}`))
	}))
	defer srv.Close()
	old := tiktokAccounts
	tiktokAccounts = &tiktok.AccountsClient{BaseURL: srv.URL, HTTP: srv.Client()}
	defer func() { tiktokAccounts = old }()

	ctx := context.Background()
	if id, err := tiktokReply(ctx, "tok", a, "Hi"); err != nil || id != "r1" {
		t.Fatalf("reply: %q %v", id, err)
	}
	if err := tiktokHide(ctx, "tok", a, true); err != nil {
		t.Fatalf("hide: %v", err)
	}
	if err := tiktokDelete(ctx, "tok", a); err != nil {
		t.Fatalf("delete: %v", err)
	}
	want := []map[string]string{
		{"path": "/business/comment/reply/create/", "business_id": "oid", "video_id": "v1", "comment_id": "c9", "text": "Hi"},
		{"path": "/business/comment/hide/", "business_id": "oid", "video_id": "v1", "comment_id": "c9", "action": "HIDE"},
		{"path": "/business/comment/delete/", "business_id": "oid", "comment_id": "c9"},
	}
	if len(bodies) != len(want) {
		t.Fatalf("calls: %v", bodies)
	}
	for i, w := range want {
		for k, v := range w {
			if bodies[i][k] != v {
				t.Fatalf("call %d %s = %q, want %q", i, k, bodies[i][k], v)
			}
		}
	}
	// Without the video TikTok cannot find the comment, so nothing is sent.
	bad := &ent.Activity{ActivityType: "comment", ExternalRef: &ref, Metadata: map[string]any{"platform": "tiktok", "account_id": "oid"}}
	if _, err := tiktokReply(ctx, "tok", bad, "Hi"); err != errTikTokTarget {
		t.Fatalf("reply without a video: %v", err)
	}
}
