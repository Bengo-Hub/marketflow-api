package publishing

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// tiktokFake is TikTok's Content Posting API: refuse is the error code of a direct post ("" takes
// it), inboxRefuse that of a video for the inbox, status what status/fetch says.
type tiktokFake struct {
	refuse, infoRefuse, inboxRefuse, status string
	direct, inbox                           []map[string]map[string]any
	srv                                     *httptest.Server
}

func newTikTokFake(t *testing.T) *tiktokFake {
	t.Helper()
	f := &tiktokFake{status: "PROCESSING_UPLOAD"}
	refused := func(w http.ResponseWriter, code string) bool {
		if code == "" {
			return false
		}
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"error":{"code":"` + code + `","message":"refused"}}`))
		return true
	}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v2/post/publish/creator_info/query/":
			if !refused(w, f.infoRefuse) {
				_, _ = w.Write([]byte(`{"data":{"privacy_level_options":["PUBLIC_TO_EVERYONE","FOLLOWER_OF_CREATOR","SELF_ONLY"],"max_video_post_duration_sec":600},"error":{"code":"ok"}}`))
			}
		case tiktokDirectPath, tiktokInboxPath:
			var in map[string]map[string]any
			_ = json.NewDecoder(r.Body).Decode(&in)
			code, id := f.refuse, "p_direct"
			if r.URL.Path == tiktokInboxPath {
				f.inbox, code, id = append(f.inbox, in), f.inboxRefuse, "p_inbox"
			} else {
				f.direct = append(f.direct, in)
			}
			if !refused(w, code) {
				_, _ = w.Write([]byte(`{"data":{"publish_id":"` + id + `","upload_url":"` + f.srv.URL + `/up"},"error":{"code":"ok"}}`))
			}
		case "/up":
			w.WriteHeader(http.StatusCreated)
		case "/v.mp4":
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(make([]byte, 1000))
		case "/v2/post/publish/status/fetch/":
			_, _ = w.Write([]byte(`{"data":{"status":"` + f.status + `"},"error":{"code":"ok"}}`))
		default:
			t.Errorf("unexpected %s", r.URL.Path)
		}
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *tiktokFake) video() Video {
	return Video{URL: f.srv.URL + "/v.mp4", Bytes: 1000, DurationMS: 20000, Width: 1080, Height: 1920, FPS: 30}
}

var tiktokScopes = []string{"user.info.basic", "video.publish", "video.upload"}

// A post TikTok refuses because it has not audited the app goes to the person's inbox in the same
// try, whatever they chose. TikTok takes no caption there, so none is sent.
func TestTikTokUnauditedGoesToTheInbox(t *testing.T) {
	for _, p := range []Post{
		{Caption: "x", TikTok: &TikTokOptions{PrivacyLevel: "PUBLIC_TO_EVERYONE", AllowDuet: true}},
		{Caption: "branded", TikTok: &TikTokOptions{PrivacyLevel: "PUBLIC_TO_EVERYONE", BrandContent: true}},
		{Caption: "autopilot"},
	} {
		f := newTikTokFake(t)
		f.refuse = TikTokUnauditedCode
		tt := NewTikTokDirect(f.srv.URL, "", false)
		var learned []bool
		tt.Learned = func(_ context.Context, passed bool) { learned = append(learned, passed) }
		st, err := tt.Start(context.Background(), Account{Token: "tok", Scopes: tiktokScopes}, f.video(), p)
		if err != nil {
			t.Fatalf("%s: %v", p.Caption, err)
		}
		if !st.Inbox || st.ExternalID != "p_inbox" || st.SessionURI == "" {
			t.Fatalf("%s: %+v", p.Caption, st)
		}
		if len(f.direct) != 1 || len(f.inbox) != 1 || f.inbox[0]["post_info"] != nil || f.inbox[0]["source_info"]["source"] != "FILE_UPLOAD" {
			t.Fatalf("%s: direct %v, inbox %v", p.Caption, f.direct, f.inbox)
		}
		if len(learned) != 1 || learned[0] {
			t.Fatalf("%s: learned %v", p.Caption, learned)
		}
	}
}

// An unaudited app posts for five people a day. The sixth goes to the inbox, and that says nothing
// about the audit.
func TestTikTokUserCapGoesToTheInbox(t *testing.T) {
	for _, atInfo := range []bool{true, false} {
		f := newTikTokFake(t)
		if atInfo {
			f.infoRefuse = tiktokUserCapCode
		} else {
			f.refuse = tiktokUserCapCode
		}
		tt := NewTikTokDirect(f.srv.URL, "", false)
		tt.Learned = func(context.Context, bool) { t.Error("the cap is not an answer about the audit") }
		st, err := tt.Start(context.Background(), Account{Token: "tok"}, f.video(), Post{Caption: "x"})
		if err != nil || !st.Inbox {
			t.Fatalf("at creator info %v: %+v %v", atInfo, st, err)
		}
	}
}

// Once the audit has passed the person's choices go through and nothing has to be switched: only a
// public post proves it, because Only me works before the audit too.
func TestTikTokDirectPostTeachesTheAudit(t *testing.T) {
	f := newTikTokFake(t)
	tt := NewTikTokDirect(f.srv.URL, "", false)
	var learned []bool
	tt.Learned = func(_ context.Context, passed bool) { learned = append(learned, passed) }
	start := func(p Post) map[string]any {
		t.Helper()
		st, err := tt.Start(context.Background(), Account{Token: "tok"}, f.video(), p)
		if err != nil || st.Inbox {
			t.Fatalf("%+v %v", st, err)
		}
		return f.direct[len(f.direct)-1]["post_info"]
	}
	if pi := start(Post{Caption: "auto"}); pi["privacy_level"] != "SELF_ONLY" || len(learned) != 0 {
		t.Fatalf("without a default: %v, learned %v", pi, learned)
	}
	pi := start(Post{TikTok: &TikTokOptions{PrivacyLevel: "FOLLOWER_OF_CREATOR", BrandContent: true, AllowComment: true}})
	if pi["privacy_level"] != "FOLLOWER_OF_CREATOR" || pi["brand_content_toggle"] != true || pi["disable_comment"] != false || len(learned) != 0 {
		t.Fatalf("the person's choice: %v, learned %v", pi, learned)
	}
	tt.DefaultPrivacy = func(context.Context) string { return "PUBLIC_TO_EVERYONE" }
	if pi := start(Post{Caption: "auto"}); pi["privacy_level"] != "PUBLIC_TO_EVERYONE" || len(learned) != 1 || !learned[0] {
		t.Fatalf("with a default: %v, learned %v", pi, learned)
	}
	if len(f.inbox) != 0 {
		t.Fatalf("an accepted post needs no inbox: %v", f.inbox)
	}
}

// A refusal another try cannot change says what to do and ends the post at once.
func TestTikTokInboxRefusals(t *testing.T) {
	f := newTikTokFake(t)
	f.refuse, f.inboxRefuse = TikTokUnauditedCode, "spam_risk_too_many_pending_share"
	tt := NewTikTokDirect(f.srv.URL, "", false)
	_, err := tt.Start(context.Background(), Account{Token: "tok"}, f.video(), Post{})
	if !isFinal(err) || !strings.Contains(err.Error(), "Five videos") {
		t.Fatalf("full inbox: %v", err)
	}
	f.inboxRefuse = "scope_not_authorized"
	if _, err = tt.Start(context.Background(), Account{Token: "tok"}, f.video(), Post{}); !isFinal(err) || !strings.Contains(err.Error(), "Connect TikTok again") {
		t.Fatalf("no permission, TikTok says so: %v", err)
	}
	n := len(f.inbox)
	if _, err = tt.Start(context.Background(), Account{Token: "tok", Scopes: []string{"video.publish"}}, f.video(), Post{}); !isFinal(err) || len(f.inbox) != n {
		t.Fatalf("no permission, known before: %v", err)
	}
	f.inboxRefuse = "internal_error"
	if _, err = tt.Start(context.Background(), Account{Token: "tok"}, f.video(), Post{}); err == nil || isFinal(err) {
		t.Fatalf("a fault at TikTok is tried again: %v", err)
	}
	if got := tiktokPlain("FAILED: " + TikTokUnauditedCode); !strings.Contains(got, "Try again") || strings.Contains(got, "unaudited_client") {
		t.Fatal(got)
	}
	if got := tiktokPlain("spam_risk_too_many_posts"); got != "spam_risk_too_many_posts" {
		t.Fatal(got)
	}
}

// The dialog keeps every choice and says where the video goes for now.
func TestTikTokUnauditedInfo(t *testing.T) {
	info := unauditedInfo(CreatorInfo{PrivacyLevels: []string{"PUBLIC_TO_EVERYONE", "SELF_ONLY"}})
	if len(info.PrivacyLevels) != 2 || !info.Unaudited || !strings.Contains(info.Note, "Inbox") {
		t.Fatalf("dialog: %+v", info)
	}
	if TikTokAudited(context.Background(), nil) || TikTokDefaultPrivacy(context.Background(), nil) != "" {
		t.Fatal("no config means not audited and no default")
	}
}

// From a refused post to a published one: no try is used up, the post waits for the person for
// days, and it is published once TikTok says the person posted it.
func TestRunnerWaitsForTheTikTokInbox(t *testing.T) {
	f := newTikTokFake(t)
	f.refuse, f.status = TikTokUnauditedCode, "PROCESSING_UPLOAD"
	now := time.Date(2027, 1, 2, 6, 0, 0, 0, time.UTC)
	acc := &tiktokAccounts{acct: Account{Token: "tok", Scopes: tiktokScopes}}
	r := NewRunner(&memStore{}, acc, nil, NewTikTokDirect(f.srv.URL, "", false))
	r.Now = func() time.Time { return now }
	j := &Job{ID: "j", TenantID: "t", AccountID: "a", Platform: TikTok, Status: StatusPending, Video: f.video(), Post: Post{Caption: "x"}}
	step := func() {
		t.Helper()
		if err := r.Step(context.Background(), j); err != nil {
			t.Fatal(err)
		}
	}
	step()
	if j.Status != StatusProcessing || j.WaitingInInbox() || j.Attempts != 0 || !j.State.Inbox {
		t.Fatalf("uploaded: %+v", j)
	}
	f.status = "SEND_TO_USER_INBOX"
	step()
	if !j.WaitingInInbox() || !j.ScheduledAt.Equal(now.Add(5*time.Minute)) {
		t.Fatalf("delivered: %+v", j)
	}
	// Three days later, long after the two hours a platform gets to process a video.
	now = now.Add(72 * time.Hour)
	step()
	if !j.WaitingInInbox() || !j.ScheduledAt.Equal(now.Add(time.Hour)) {
		t.Fatalf("three days: %+v", j)
	}
	// Not being able to look is no failure: the person already has the video.
	acc.err = errors.New("gone")
	step()
	if !j.WaitingInInbox() || j.Attempts != 0 {
		t.Fatalf("account not readable: %+v", j)
	}
	acc.err = nil
	f.status = "PUBLISH_COMPLETE"
	step()
	if j.Status != StatusPublished || j.Error != "" {
		t.Fatalf("posted by the person: %+v", j)
	}
	if len(f.inbox) != 1 {
		t.Fatalf("one video in the inbox, got %d", len(f.inbox))
	}
}

// A video the person never posts ends after seven days with words that fit both cases.
func TestRunnerEndsAnUnusedInboxPost(t *testing.T) {
	f := newTikTokFake(t)
	f.status = "SEND_TO_USER_INBOX"
	now := time.Date(2027, 1, 10, 6, 0, 0, 0, time.UTC)
	since := now.Add(-InboxMaxWait - time.Minute)
	r := NewRunner(&memStore{}, &tiktokAccounts{}, nil, NewTikTokDirect(f.srv.URL, "", false))
	r.Now = func() time.Time { return now }
	j := &Job{ID: "j", Platform: TikTok, Status: StatusProcessing, State: UploadState{ExternalID: "p_inbox", Inbox: true, InboxSince: &since}}
	if err := r.Step(context.Background(), j); err != nil {
		t.Fatal(err)
	}
	if j.Status != StatusFailed || j.Error != inboxOverdue {
		t.Fatalf("%+v", j)
	}
}

type tiktokAccounts struct {
	acct Account
	err  error
}

func (a *tiktokAccounts) Account(context.Context, string, string) (Account, error) {
	return a.acct, a.err
}
