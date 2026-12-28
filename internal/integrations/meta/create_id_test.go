package meta

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Every create returns an id or an error with Meta's own answer: on 2026-12-28 Meta answered an ad's
// creation with success and no id, and nobody noticed.
func TestCreatesNeedAnID(t *testing.T) {
	answer := ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(answer)) }))
	defer srv.Close()
	c := NewClient("")
	c.baseURL = srv.URL
	ctx := context.Background()
	creates := map[string]func() (string, error){
		"ad":       func() (string, error) { return c.CreateAd(ctx, "tok", "1", "n", "as", "cr") },
		"creative": func() (string, error) { return c.CreateAdCreative(ctx, "tok", "1", CreativeInput{}) },
		"video":    func() (string, error) { return c.UploadAdVideo(ctx, "tok", "1", "https://m/v.mp4", "n") },
		"pixel":    func() (string, error) { return c.CreatePixel(ctx, "tok", "1", "n") },
		"campaign": func() (string, error) {
			r, err := c.CreateCampaign(ctx, "tok", "1", CampaignInput{Name: "n", Objective: "OUTCOME_TRAFFIC", Status: "PAUSED"})
			if err != nil {
				return "", err
			}
			return r.ID, nil
		},
	}
	for name, create := range creates {
		answer = `{"id":"77"}`
		if id, err := create(); err != nil || id != "77" {
			t.Errorf("%s: %q %v", name, id, err)
		}
		answer = `{"success":true}`
		if id, err := create(); err == nil || id != "" || !strings.Contains(err.Error(), `{"success":true}`) || strings.Contains(err.Error(), "tok") {
			t.Errorf("%s without an id: %q %v", name, id, err)
		}
		// An error sent with a success status keeps its code, so callers still know a rate limit.
		answer = `{"error":{"message":"Too many calls","code":613}}`
		var ge *GraphError
		if _, err := create(); !errors.As(err, &ge) || !ge.RateLimited() {
			t.Errorf("%s with an error inside: %v", name, err)
		}
	}
}

func TestFindAdAndQuietStatusRefusal(t *testing.T) {
	answer, path := "", ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path = r.Method + " " + r.URL.Path
		_, _ = w.Write([]byte(answer))
	}))
	defer srv.Close()
	c := NewClient("")
	c.baseURL = srv.URL
	ctx := context.Background()

	answer = `{"data":[{"id":"1","name":"Boost 2"},{"id":"2","name":"Boost"}]}`
	if id, err := c.FindAd(ctx, "tok", "as9", "Boost"); err != nil || id != "2" || !strings.HasSuffix(path, "/as9/ads") {
		t.Fatalf("found %q %v at %s", id, err, path)
	}
	if id, err := c.FindAd(ctx, "tok", "as9", "Other"); err != nil || id != "" {
		t.Fatalf("no such ad: %q %v", id, err)
	}
	// A switch Meta answers with "not done" is not a switch.
	answer = `{"success":false}`
	if err := c.SetStatus(ctx, "tok", "77", "ACTIVE"); err == nil {
		t.Fatal("a refused switch passed as done")
	}
	answer = `{"success":true}`
	if err := c.SetStatus(ctx, "tok", "77", "ACTIVE"); err != nil {
		t.Fatal(err)
	}
}
