package publishing

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bengobox/marketflow-api/internal/ent"
)

// Comments are on by default on every platform (owner, 2026-11-29); unticking "Allow comments"
// turns them off where the platform's API allows it.

func TestTikTokFallbackFollowsAllowComments(t *testing.T) {
	ci := tiktokCreator{PrivacyLevelOptions: []string{"SELF_ONLY"}}
	on, err := tiktokPostInfo(ci, Post{}, "SELF_ONLY")
	if err != nil || on["disable_comment"] != false {
		t.Fatalf("comments must be on by default: %v %v", on, err)
	}
	off, err := tiktokPostInfo(ci, Post{DisableComments: true}, "SELF_ONLY")
	if err != nil || off["disable_comment"] != true {
		t.Fatalf("unticked comments must send disable_comment=true: %v %v", off, err)
	}
	// The person's own TikTok choices win over the shared tick.
	chosen, err := tiktokPostInfo(ci, Post{DisableComments: true, TikTok: &TikTokOptions{PrivacyLevel: "SELF_ONLY", AllowComment: true}}, "")
	if err != nil || chosen["disable_comment"] != false {
		t.Fatalf("the TikTok choice must win: %v %v", chosen, err)
	}
}

func TestYouTubeMadeForKidsIsSentAsChosen(t *testing.T) {
	for _, kids := range []bool{false, true} {
		var meta map[string]any
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewDecoder(r.Body).Decode(&meta)
			w.Header().Set("Location", "https://upload.example/session")
			w.WriteHeader(http.StatusOK)
		}))
		yt := NewYouTubeShorts(srv.URL+"/upload", srv.URL+"/api", "")
		if _, err := yt.Start(context.Background(), Account{Token: "t"}, Video{Bytes: 10}, Post{Caption: "Hi", MadeForKids: kids}); err != nil {
			t.Fatal(err)
		}
		srv.Close()
		status, _ := meta["status"].(map[string]any)
		if v, ok := status["selfDeclaredMadeForKids"]; !ok || v != kids {
			t.Fatalf("selfDeclaredMadeForKids must always be sent explicitly as %v: %v", kids, meta)
		}
	}
}

func TestInstagramCommentsOffAfterPublish(t *testing.T) {
	igPollEvery, igPollFor = 10*time.Millisecond, time.Second
	defer func() { igPollEvery, igPollFor = time.Minute, 5*time.Minute }()

	for _, disable := range []bool{false, true} {
		var switched atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/v26.0/c1":
				_, _ = w.Write([]byte(`{"status_code":"FINISHED"}`))
			case r.Method == http.MethodPost && r.URL.Path == "/v26.0/ig1/media_publish":
				_, _ = w.Write([]byte(`{"id":"m77"}`))
			case r.Method == http.MethodPost && r.URL.Path == "/v26.0/m77":
				b, _ := io.ReadAll(r.Body)
				f, _ := url.ParseQuery(string(b))
				if f.Get("comment_enabled") != "false" {
					t.Errorf("comments form: %v", f)
				}
				switched.Add(1)
				_, _ = w.Write([]byte(`{"success":true}`))
			default:
				t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		ig := NewInstagramReels(srv.URL + "/v26.0")
		st, err := ig.Finish(context.Background(), Account{ExternalID: "ig1", Token: "t"}, Post{DisableComments: disable}, UploadState{ExternalID: "c1"})
		srv.Close()
		if err != nil || st.ExternalID != "m77" {
			t.Fatalf("finish: %+v %v", st, err)
		}
		want := int32(0)
		if disable {
			want = 1
		}
		if switched.Load() != want {
			t.Fatalf("disable=%v: comment switch called %d times", disable, switched.Load())
		}
	}
}

func TestInstagramCommentSwitchFailureKeepsThePost(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet:
			_, _ = w.Write([]byte(`{"status_code":"FINISHED"}`))
		case strings.HasSuffix(r.URL.Path, "/media_publish"):
			_, _ = w.Write([]byte(`{"id":"m1"}`))
		default:
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"nope"}}`))
		}
	}))
	defer srv.Close()
	ig := NewInstagramReels(srv.URL)
	st, err := ig.Finish(context.Background(), Account{ExternalID: "ig1", Token: "t"}, Post{DisableComments: true}, UploadState{ExternalID: "c1"})
	if err != nil || st.ExternalID != "m1" {
		t.Fatalf("a published reel must not fail on the comment switch: %+v %v", st, err)
	}
}

func TestAccountPicture(t *testing.T) {
	page := &ent.ConnectedAccount{AccountType: "facebook_page", ExternalID: "123"}
	if got := accountPicture(page); !strings.HasSuffix(got, "/123/picture?type=square") {
		t.Fatalf("page picture %q", got)
	}
	ch := &ent.ConnectedAccount{AccountType: "youtube_channel", Metadata: map[string]any{"picture_url": "https://yt.example/a.jpg"}}
	if got := accountPicture(ch); got != "https://yt.example/a.jpg" {
		t.Fatalf("channel picture %q", got)
	}
	if got := accountPicture(&ent.ConnectedAccount{AccountType: "tiktok_creator"}); got != "" {
		t.Fatalf("no picture saved must be empty, got %q", got)
	}
}
