package meta

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The Page's uploaded photos are read with the Page token, each at its largest size.
func TestPagePhotosLargestImage(t *testing.T) {
	var path, typ, tok, limit string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("method %s: only reads are allowed", r.Method)
		}
		path, typ, tok, limit = r.URL.Path, r.URL.Query().Get("type"), r.URL.Query().Get("access_token"), r.URL.Query().Get("limit")
		_, _ = w.Write([]byte(`{"data":[
			{"name":"Aloe gel restock","link":"https://fb.example/p/1","images":[{"source":"https://cdn.example/small.jpg","width":130,"height":130},{"source":"https://cdn.example/big.jpg","width":1080,"height":1080}]},
			{"name":"no image","images":[]},
			{"name":"Shea butter","images":[{"source":"https://cdn.example/shea.jpg","width":720,"height":720}]}]}`))
	}))
	defer srv.Close()
	c := NewClient("")
	c.baseURL = srv.URL
	pics, err := c.PagePhotos(context.Background(), "page-token", "123", 5)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(path, "/123/photos") || typ != "uploaded" || tok != "page-token" || limit != "5" {
		t.Fatalf("request %s type=%s token=%s limit=%s", path, typ, tok, limit)
	}
	if len(pics) != 2 || pics[0].URL != "https://cdn.example/big.jpg" || pics[0].Caption != "Aloe gel restock" || pics[1].URL != "https://cdn.example/shea.jpg" {
		t.Fatalf("pictures %+v", pics)
	}
	if got, _ := c.PagePhotos(context.Background(), "t", "1", 0); got != nil {
		t.Fatal("a zero limit made a call")
	}
}

// Instagram media: pictures as they are, every picture of a carousel, a video's cover when Meta
// gives one, a video without a cover skipped, cut at the limit.
func TestInstagramMediaKinds(t *testing.T) {
	var path, fields string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path, fields = r.URL.Path, r.URL.Query().Get("fields")
		_, _ = w.Write([]byte(`{"data":[
			{"media_type":"IMAGE","media_url":"https://ig.example/a.jpg","caption":"Aloe vera gel"},
			{"media_type":"VIDEO","media_url":"https://ig.example/v.mp4","caption":"no cover"},
			{"media_type":"VIDEO","media_url":"https://ig.example/v2.mp4","thumbnail_url":"https://ig.example/v2.jpg","caption":"reel"},
			{"media_type":"CAROUSEL_ALBUM","caption":"two","children":{"data":[
				{"media_type":"IMAGE","media_url":"https://ig.example/c1.jpg"},
				{"media_type":"VIDEO","media_url":"https://ig.example/c2.mp4"},
				{"media_type":"IMAGE","media_url":"https://ig.example/c3.jpg"}]}}]}`))
	}))
	defer srv.Close()
	c := NewClient("")
	c.baseURL = srv.URL
	pics, err := c.InstagramMedia(context.Background(), "tok", "1789", 10)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(path, "/1789/media") || !strings.Contains(fields, "children{") || !strings.Contains(fields, "thumbnail_url") {
		t.Fatalf("request %s fields=%s", path, fields)
	}
	var urls []string
	for _, p := range pics {
		urls = append(urls, p.URL)
	}
	want := "https://ig.example/a.jpg https://ig.example/v2.jpg https://ig.example/c1.jpg https://ig.example/c3.jpg"
	if strings.Join(urls, " ") != want {
		t.Fatalf("got %v", urls)
	}
	if pics[2].Caption != "two" {
		t.Fatalf("a carousel picture lost its caption: %+v", pics[2])
	}
	short, _ := c.InstagramMedia(context.Background(), "tok", "1789", 2)
	if len(short) != 2 {
		t.Fatalf("limit not kept: %d", len(short))
	}
}

// A Graph refusal (no permission) is an error the caller can skip.
func TestInstagramMediaRefused(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"error":{"message":"(#10) Application does not have permission","code":10}}`))
	}))
	defer srv.Close()
	c := NewClient("")
	c.baseURL = srv.URL
	if _, err := c.InstagramMedia(context.Background(), "tok", "1", 5); err == nil {
		t.Fatal("refusal not reported")
	}
}
