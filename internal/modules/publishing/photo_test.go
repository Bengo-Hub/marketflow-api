package publishing

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// photoAdapter is a platform that takes pictures; it counts posts so a second post shows.
type photoAdapter struct {
	*fakeAdapter
	posts int
	err   error
}

func (p *photoAdapter) PostPhoto(context.Context, Account, Video, Post) (Result, error) {
	p.posts++
	if p.err != nil {
		return Result{}, p.err
	}
	return Result{Done: true, Published: true, ExternalID: "post-1", Permalink: "https://fb/post-1"}, nil
}

type metaAccounts struct{}

func (metaAccounts) Account(context.Context, string, string) (Account, error) {
	return Account{Token: "t", Scopes: []string{"pages_show_list", "pages_read_engagement", "pages_manage_posts", "instagram_basic", "instagram_content_publish"}}, nil
}

func photoJob(platform string) *Job {
	return &Job{ID: "j", Platform: platform, Status: StatusPending,
		Video: Video{URL: "https://m/poster.jpg", Bytes: 1, Width: 1080, Height: 1080},
		Post:  Post{Media: MediaPhoto, Caption: "Fresh shea butter"}}
}

// An approved poster posts as a picture in one step (owner, 2026-12-03), with no upload or
// processing poll, and a published job never posts again.
func TestRunnerPostsAPhoto(t *testing.T) {
	ad := &photoAdapter{fakeAdapter: &fakeAdapter{platform: Facebook}}
	st := &memStore{}
	r := NewRunner(st, metaAccounts{}, switches{Facebook: true}, ad)
	j := photoJob(Facebook)
	if err := r.Step(context.Background(), j); err != nil {
		t.Fatal(err)
	}
	if j.Status != StatusPublished || j.ExternalID != "post-1" || ad.posts != 1 || ad.starts != 0 || len(st.saves) != 2 {
		t.Fatalf("photo: %+v posts=%d starts=%d saves=%d", j, ad.posts, ad.starts, len(st.saves))
	}
	if st.saves[0].Status != StatusUploading {
		t.Fatal("the job is marked uploading before the platform is called")
	}
	_ = r.Step(context.Background(), j)
	if ad.posts != 1 {
		t.Fatal("a published picture must never post again")
	}
}

// A refused picture is retried from the start; a job found mid-post (a crash after the call) is
// never posted again on its own.
func TestRunnerPhotoRetryAndCrash(t *testing.T) {
	ad := &photoAdapter{fakeAdapter: &fakeAdapter{platform: Facebook}, err: errors.New("graph down")}
	st := &memStore{}
	r := NewRunner(st, metaAccounts{}, switches{Facebook: true}, ad)
	j := photoJob(Facebook)
	_ = r.Step(context.Background(), j)
	if j.Status != StatusPending || j.Attempts != 1 {
		t.Fatalf("retry: %+v", j)
	}
	crashed := photoJob(Facebook)
	crashed.Status = StatusUploading
	ad.err = nil
	_ = r.Step(context.Background(), crashed)
	if crashed.Status != StatusFailed || ad.posts != 1 || !strings.Contains(crashed.Error, "check the page") {
		t.Fatalf("crash: %+v posts=%d", crashed, ad.posts)
	}
}

// YouTube and TikTok take videos only; Instagram takes a JPEG between 4:5 and 1.91:1.
func TestPhotoPreflight(t *testing.T) {
	scopes := []string{"pages_show_list", "pages_read_engagement", "pages_manage_posts", "instagram_basic", "instagram_content_publish"}
	p := Post{Media: MediaPhoto, Caption: "hi"}
	square := Video{URL: "https://m/a.jpg", Width: 1080, Height: 1080}
	if got := Preflight(Facebook, square, p, scopes, 0); len(got) != 0 {
		t.Fatalf("facebook square: %v", got)
	}
	if got := Preflight(Instagram, square, p, scopes, 0); len(got) != 0 {
		t.Fatalf("instagram square: %v", got)
	}
	tall := Video{URL: "https://m/a.jpg", Width: 1080, Height: 1920}
	if got := Preflight(Instagram, tall, p, scopes, 0); len(got) != 1 || !strings.Contains(got[0], "4:5") {
		t.Fatalf("instagram 9:16: %v", got)
	}
	if got := Preflight(Facebook, tall, p, scopes, 0); len(got) != 0 {
		t.Fatalf("facebook takes a tall picture: %v", got)
	}
	if got := Preflight(Instagram, Video{URL: "https://m/a.png?x=1", Width: 1080, Height: 1080}, p, scopes, 0); len(got) != 1 || !strings.Contains(got[0], "JPEG") {
		t.Fatalf("instagram png: %v", got)
	}
	if got := Preflight(TikTok, square, p, nil, 0); len(got) != 1 || !strings.Contains(got[0], "videos only") {
		t.Fatalf("tiktok: %v", got)
	}
}

// Facebook: POST /{page}/photos with url and caption, the AI label on the post, then the permalink.
func TestFacebookPostPhoto(t *testing.T) {
	var form string
	var labels int
	refuseLabel := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/page-1_post-1":
			_ = r.ParseForm()
			labels++
			if refuseLabel || r.PostForm.Get("is_ai_generated") != "true" {
				http.Error(w, `{"error":{"message":"no"}}`, http.StatusBadRequest)
				return
			}
			_, _ = w.Write([]byte(`{"success":true}`))
		case r.Method == http.MethodPost && r.URL.Path == "/page-1/photos":
			_ = r.ParseForm()
			form = r.PostForm.Encode()
			_, _ = w.Write([]byte(`{"id":"photo-1","post_id":"page-1_post-1"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/page-1_post-1":
			_, _ = w.Write([]byte(`{"permalink_url":"/shea/posts/1"}`))
		default:
			http.Error(w, "unexpected "+r.URL.Path, http.StatusNotFound)
		}
	}))
	defer srv.Close()
	f := NewFacebookReels(srv.URL)
	res, err := f.PostPhoto(context.Background(), Account{ExternalID: "page-1", Token: "t"}, Video{URL: "https://m/poster.jpg"}, Post{Media: MediaPhoto, Caption: "Fresh"})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Published || res.ExternalID != "page-1_post-1" || res.Permalink != "https://www.facebook.com/shea/posts/1" ||
		!strings.Contains(form, "url=https%3A%2F%2Fm%2Fposter.jpg") || !strings.Contains(form, "caption=Fresh") {
		t.Fatalf("res=%+v form=%s", res, form)
	}
	if labels != 0 {
		t.Fatal("a picture without the tick was labelled as AI made")
	}
	made := Post{Media: MediaPhoto, Caption: "Fresh", AIGenerated: true}
	acct, pic := Account{ExternalID: "page-1", Token: "t"}, Video{URL: "https://m/poster.jpg"}
	if res, err := f.PostPhoto(context.Background(), acct, pic, made); err != nil || !res.Published || labels != 1 {
		t.Fatalf("labelled: %+v %v, %d label calls", res, err, labels)
	}
	// A refused label leaves the post published, so the job never posts it twice.
	refuseLabel, labels = true, 0
	if res, err := f.PostPhoto(context.Background(), acct, pic, made); err != nil || !res.Published || labels != 2 {
		t.Fatalf("label refused: %+v %v, %d label calls", res, err, labels)
	}
}

// Instagram: an image container, FINISHED, media_publish, then the permalink.
func TestInstagramPostPhoto(t *testing.T) {
	var published bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/content_publishing_limit"):
			_, _ = w.Write([]byte(`{"data":[{"quota_usage":1,"config":{"quota_total":50}}]}`))
		case r.Method == http.MethodPost && r.URL.Path == "/ig-1/media":
			_ = r.ParseForm()
			if r.PostForm.Get("image_url") != "https://m/poster.jpg" || r.PostForm.Get("media_type") != "" || r.PostForm.Get("is_ai_generated") != "true" {
				http.Error(w, "bad container", http.StatusBadRequest)
				return
			}
			_, _ = w.Write([]byte(`{"id":"c-1"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/c-1":
			_, _ = w.Write([]byte(`{"status_code":"FINISHED"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/ig-1/media_publish":
			published = true
			_, _ = w.Write([]byte(`{"id":"m-1"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/m-1":
			_, _ = w.Write([]byte(`{"permalink":"https://instagram.com/p/1"}`))
		default:
			http.Error(w, "unexpected "+r.URL.Path, http.StatusNotFound)
		}
	}))
	defer srv.Close()
	g := NewInstagramReels(srv.URL)
	res, err := g.PostPhoto(context.Background(), Account{ExternalID: "ig-1", Token: "t"}, Video{URL: "https://m/poster.jpg"}, Post{Media: MediaPhoto, Caption: "Fresh", AIGenerated: true})
	if err != nil {
		t.Fatal(err)
	}
	if !published || res.ExternalID != "m-1" || res.Permalink != "https://instagram.com/p/1" {
		t.Fatalf("res=%+v", res)
	}
}
