package publishing

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/bengobox/marketflow-api/internal/modules/learning"
)

// The answers are the documented shapes of the Graph API and the YouTube Data API (2026-12-29).
func TestFiguresOfEachPlatform(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("%s %s: only reads", r.Method, r.URL.Path)
		}
		q := r.URL.Query()
		switch r.URL.Path {
		case "/v27.0/reel1":
			if strings.Contains(q.Get("fields"), "shares") {
				t.Errorf("a video has no shares field: %s", q.Get("fields"))
			}
			_, _ = w.Write([]byte(`{"likes":{"data":[],"summary":{"total_count":12}},"comments":{"data":[],"summary":{"total_count":3}},"id":"reel1"}`))
		case "/v27.0/page_post1":
			if !strings.Contains(q.Get("fields"), "shares") {
				t.Errorf("a post has shares: %s", q.Get("fields"))
			}
			_, _ = w.Write([]byte(`{"likes":{"summary":{"total_count":5}},"comments":{"summary":{"total_count":1}},"shares":{"count":2},"id":"page_post1"}`))
		case "/v27.0/ig1":
			_, _ = w.Write([]byte(`{"like_count":40,"comments_count":4,"shares_count":6,"id":"ig1"}`))
		case "/videos":
			if r.Header.Get("Authorization") != "Bearer tok" || q.Get("part") != "statistics" {
				t.Errorf("youtube call: %v", r.URL)
			}
			if q.Get("id") == "gone" {
				_, _ = w.Write([]byte(`{"items":[]}`))
				return
			}
			_, _ = w.Write([]byte(`{"items":[{"id":"yt1","statistics":{"viewCount":"1500","likeCount":"30","commentCount":"2"}}]}`))
		default:
			t.Errorf("unexpected %s", r.URL.Path)
		}
	}))
	defer srv.Close()
	ctx, acct := context.Background(), Account{Token: "tok"}
	fb, ig, yt := NewFacebookReels(srv.URL+"/v27.0"), NewInstagramReels(srv.URL+"/v27.0"), NewYouTubeShorts("", srv.URL, "")

	for _, c := range []struct {
		r    FigureReader
		id   string
		want learning.PostFigures
	}{
		{fb, "reel1", learning.PostFigures{Likes: 12, Comments: 3}},
		{fb, "page_post1", learning.PostFigures{Likes: 5, Comments: 1, Shares: 2}},
		{ig, "ig1", learning.PostFigures{Likes: 40, Comments: 4, Shares: 6}},
		{yt, "yt1", learning.PostFigures{Views: 1500, Likes: 30, Comments: 2}},
	} {
		got, err := c.r.Figures(ctx, acct, c.id)
		if err != nil || got != c.want {
			t.Errorf("%s %s: %+v %v, want %+v", c.r.Platform(), c.id, got, err, c.want)
		}
	}
	if _, err := yt.Figures(ctx, acct, "gone"); !errors.Is(err, ErrAlreadyGone) {
		t.Errorf("a deleted video: %v", err)
	}
	for _, r := range []FigureReader{fb, ig, yt} {
		if _, err := r.Figures(ctx, acct, ""); err == nil {
			t.Errorf("%s: a post without an id must not be read", r.Platform())
		}
	}
}

// Go puts the whole address into a connection error, and Meta's address carries the token.
func TestFiguresErrorHidesTheToken(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	base := srv.URL
	srv.Close() // nothing listens any more
	_, err := NewFacebookReels(base+"/v27.0").Figures(context.Background(), Account{Token: "secret-page-token"}, "reel1")
	if err == nil || strings.Contains(err.Error(), "secret-page-token") || strings.Contains(err.Error(), "access_token") {
		t.Fatalf("the error must name the fault without the token: %v", err)
	}
}
