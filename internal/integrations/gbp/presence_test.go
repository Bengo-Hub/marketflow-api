package gbp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// Copies of what ordering decodes (ordering e1edba1, service_presence.go and the photo handler),
// so a drift in MarketFlow's requests fails here.
type orderingLocationUpdate struct {
	Description  *string      `json:"description"`
	RegularHours []TimePeriod `json:"regular_hours"`
	PrimaryPhone *string      `json:"primary_phone"`
	WebsiteURI   *string      `json:"website_uri"`
}

type orderingPostInput struct {
	TopicType string `json:"topic_type"`
	Summary   string `json:"summary"`
	MediaURL  string `json:"media_url"`
	CTA       struct {
		ActionType string `json:"action_type"`
		URL        string `json:"url"`
	} `json:"cta"`
	Event struct {
		Title string `json:"title"`
		Start string `json:"start"`
		End   string `json:"end"`
	} `json:"event"`
}

func TestPresenceContract(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-API-Key") != "k" {
			t.Errorf("no service key on %s", r.URL.Path)
		}
		base := "/api/v1/s2s/t1/google"
		switch r.Method + " " + r.URL.Path {
		case "PATCH " + base + "/location":
			var in orderingLocationUpdate
			_ = json.NewDecoder(r.Body).Decode(&in)
			if in.Description == nil || *in.Description != "We fix phones" || in.PrimaryPhone != nil || in.WebsiteURI != nil {
				t.Errorf("location update %+v", in)
			}
			_, _ = w.Write([]byte(`{"name":"locations/9","title":"Fixit","profile":{"description":"We fix phones"},
				"phoneNumbers":{"primaryPhone":"+254700000000","additionalPhones":["+254711"]},"websiteUri":"https://fixit.example",
				"metadata":{"placeId":"P1","newReviewUri":"https://g.page/r/x/review"}}`))
		case "POST " + base + "/posts":
			var in orderingPostInput
			_ = json.NewDecoder(r.Body).Decode(&in)
			if in.TopicType != "EVENT" || in.CTA.ActionType != "BOOK" || in.Event.Start != "2026-12-20" || in.MediaURL == "" {
				t.Errorf("post %+v", in)
			}
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"name":"accounts/1/locations/9/localPosts/55","topicType":"EVENT","summary":"Open day","state":"LIVE"}`))
		case "DELETE " + base + "/posts/55":
			_, _ = w.Write([]byte(`{"status":"deleted"}`))
		case "POST " + base + "/photos":
			var in map[string]string
			_ = json.NewDecoder(r.Body).Decode(&in)
			if in["source_url"] != "https://cdn.example/a.jpg" || in["category"] != "COVER" {
				t.Errorf("photo %v", in)
			}
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"name":"m/1","mediaFormat":"PHOTO","googleUrl":"https://lh3/x","locationAssociation":{"category":"COVER"}}`))
		case "GET " + base + "/performance":
			if q := r.URL.Query(); q.Get("from") != "2026-11-01" || q.Get("metrics") != "CALL_CLICKS,WEBSITE_CLICKS" {
				t.Errorf("performance query %v", q)
			}
			_, _ = w.Write([]byte(`{"from":"2026-11-01","to":"2026-11-28","metrics":{"CALL_CLICKS":[{"date":"2026-11-03","value":4}]}}`))
		case "GET " + base + "/keywords":
			_, _ = w.Write([]byte(`{"keywords":[{"keyword":"phone repair","value":15,"below_threshold":true}],"next_page_token":"n2"}`))
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
	}))
	defer srv.Close()
	c := Client{Base: srv.URL, Key: "k"}
	ctx := context.Background()

	desc := "We fix phones"
	loc, err := c.UpdateLocation(ctx, "t1", LocationUpdate{Description: &desc})
	if err != nil || loc.Metadata.NewReviewURI == "" || loc.PhoneNumbers.AdditionalPhones[0] != "+254711" {
		t.Fatalf("location %+v %v", loc, err)
	}
	post, err := c.CreatePost(ctx, "t1", PostInput{TopicType: "EVENT", Summary: "Open day", MediaURL: "https://cdn.example/a.jpg",
		CTA: &PostCTA{ActionType: "BOOK", URL: "https://fixit.example/book"}, Event: &PostEvent{Title: "Open day", Start: "2026-12-20", End: "2026-12-20"}})
	if err != nil || post.ID() != "55" || post.State != "LIVE" {
		t.Fatalf("post %+v %v", post, err)
	}
	if err := c.DeletePost(ctx, "t1", post.ID()); err != nil {
		t.Fatal(err)
	}
	ph, err := c.AddPhoto(ctx, "t1", "https://cdn.example/a.jpg", "COVER", "")
	if err != nil || ph.LocationAssociation.Category != "COVER" {
		t.Fatalf("photo %+v %v", ph, err)
	}
	perf, err := c.Performance(ctx, "t1", time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 11, 28, 0, 0, 0, 0, time.UTC), "CALL_CLICKS", "WEBSITE_CLICKS")
	if err != nil || perf.Metrics["CALL_CLICKS"][0].Value != 4 {
		t.Fatalf("performance %+v %v", perf, err)
	}
	kw, err := c.Keywords(ctx, "t1", time.Time{}, time.Time{}, "")
	if err != nil || !kw.Keywords[0].Below || kw.NextPageToken != "n2" {
		t.Fatalf("keywords %+v %v", kw, err)
	}
}
