package meta

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestPageInfoReadAndUpdate(t *testing.T) {
	var form url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			if r.URL.Query().Get("fields") != PageInfoFields || r.URL.Query().Get("access_token") != "pt" {
				t.Errorf("read query %v", r.URL.Query())
			}
			_, _ = w.Write([]byte(`{"about":"Bread","website":"https://loaf.example","hours":{"mon_1_open":"08:00","mon_1_close":"17:00"}}`))
			return
		}
		_ = r.ParseForm()
		form = r.PostForm
		_, _ = w.Write([]byte(`{"success":true}`))
	}))
	defer srv.Close()
	c := NewClient("")
	c.baseURL = srv.URL
	ctx := context.Background()
	info, err := c.GetPageInfo(ctx, "pt", "9")
	if err != nil || info.About != "Bread" || info.Hours["mon_1_open"] != "08:00" {
		t.Fatalf("%+v %v", info, err)
	}
	about, site := "Fresh bread", "https://loaf.example/"
	if err := c.UpdatePageInfo(ctx, "pt", "9", PageUpdate{About: &about, Website: &site, Hours: map[string]string{"tue_1_open": "09:00"}}); err != nil {
		t.Fatal(err)
	}
	if form.Get("about") != "Fresh bread" || form.Get("website") != site || !strings.Contains(form.Get("hours"), `"tue_1_open":"09:00"`) || form.Has("phone") {
		t.Fatalf("form %v", form)
	}
	bad := "http://insecure.example"
	if err := c.UpdatePageInfo(ctx, "pt", "9", PageUpdate{Website: &bad}); err == nil {
		t.Fatal("an http website was sent")
	}
}
