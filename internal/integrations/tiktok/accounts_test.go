package tiktok

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The client sends the exact shapes the Accounts API reads and decodes its {code, message, data}.
func TestAccountsClientRequestsAndAnswers(t *testing.T) {
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		seen = append(seen, r.Method+" "+r.URL.Path)
		switch r.URL.Path {
		case "/tt_user/oauth2/token/":
			var in map[string]string
			_ = json.Unmarshal(body, &in)
			if in["auth_code"] != "c1" || in["grant_type"] != "authorization_code" || in["client_id"] != "app" || in["client_secret"] != "sec" {
				t.Errorf("token body: %v", in)
			}
			_, _ = w.Write([]byte(`{"code":0,"message":"OK","data":{"access_token":"at","refresh_token":"rt","expires_in":86400,"refresh_token_expires_in":31536000,"open_id":"oid","scope":["comment.list","video.list"]}}`))
		case "/business/video/list/":
			if r.Header.Get("Access-Token") != "at" || r.URL.Query().Get("business_id") != "oid" {
				t.Errorf("video list: %s %s", r.Header.Get("Access-Token"), r.URL.RawQuery)
			}
			_, _ = w.Write([]byte(`{"code":0,"data":{"videos":[{"item_id":"v1","caption":"Kids coding","create_time":1765300000,"comments":2}],"has_more":false}}`))
		case "/business/comment/list/":
			if r.URL.Query().Get("video_id") != "v1" || r.URL.Query().Get("cursor") != "" {
				t.Errorf("comment list: %s", r.URL.RawQuery)
			}
			_, _ = w.Write([]byte(`{"code":0,"data":{"comments":[{"comment_id":"c9","video_id":"v1","text":"Price?","username":"amina","display_name":"Amina","unique_identifier":"u1","status":"PUBLIC","create_time":1765300100,"owner":false}],"cursor":30,"has_more":true}}`))
		case "/business/comment/reply/create/":
			var in map[string]string
			_ = json.Unmarshal(body, &in)
			if in["comment_id"] != "c9" || in["video_id"] != "v1" || in["business_id"] != "oid" || in["text"] != "Hi" {
				t.Errorf("reply body: %v", in)
			}
			_, _ = w.Write([]byte(`{"code":0,"data":{"comment_id":"r1"}}`))
		case "/business/comment/hide/":
			if !strings.Contains(string(body), `"action":"HIDE"`) {
				t.Errorf("hide body: %s", body)
			}
			_, _ = w.Write([]byte(`{"code":0,"data":{}}`))
		case "/business/comment/delete/":
			_, _ = w.Write([]byte(`{"code":40105,"message":"access token invalid"}`))
		}
	}))
	defer srv.Close()
	c := &AccountsClient{BaseURL: srv.URL, HTTP: srv.Client()}
	ctx := context.Background()

	tok, err := c.ExchangeCode(ctx, "app", "sec", "c1", "https://x/cb")
	if err != nil || tok.OpenID != "oid" || tok.Refresh != "rt" || tok.ExpiresIn.Hours() != 24 || tok.Scope != "comment.list,video.list" {
		t.Fatalf("token: %+v %v", tok, err)
	}
	vids, err := c.ListVideos(ctx, "at", "oid", 50)
	if err != nil || len(vids) != 1 || vids[0].ID != "v1" || vids[0].CreatedAt.IsZero() {
		t.Fatalf("videos: %+v %v", vids, err)
	}
	list, next, err := c.ListComments(ctx, "at", "oid", "v1", "")
	if err != nil || len(list) != 1 || next != "30" || list[0].UserID != "u1" || list[0].DisplayName != "Amina" || list[0].Hidden {
		t.Fatalf("comments: %+v %q %v", list, next, err)
	}
	if id, err := c.ReplyToComment(ctx, "at", "oid", "v1", "c9", "Hi"); err != nil || id != "r1" {
		t.Fatalf("reply: %q %v", id, err)
	}
	if _, err := c.ReplyToComment(ctx, "at", "oid", "v1", "c9", strings.Repeat("a", MaxCommentReply+1)); err == nil {
		t.Fatal("a reply over 150 characters must be refused before TikTok sees it")
	}
	if err := c.HideComment(ctx, "at", "oid", "v1", "c9", true); err != nil {
		t.Fatalf("hide: %v", err)
	}
	err = c.DeleteComment(ctx, "at", "oid", "c9")
	var ae *AccountsError
	if !errors.As(err, &ae) || !ae.Revoked() {
		t.Fatalf("delete error: %v", err)
	}
	if len(seen) != 6 {
		t.Fatalf("calls: %v", seen)
	}
}

func TestScopeText(t *testing.T) {
	for raw, want := range map[string]string{`"a,b"`: "a,b", `["a","b"]`: "a,b", `[1,2]`: "1,2", `null`: ""} {
		if got := scopeText(json.RawMessage(raw)); got != want {
			t.Errorf("scopeText(%s) = %q, want %q", raw, got, want)
		}
	}
}
