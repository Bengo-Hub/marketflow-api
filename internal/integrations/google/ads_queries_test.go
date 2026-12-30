package google

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// selects reports whether the query's SELECT names the field.
func selects(q, field string) bool {
	fields, _, _ := strings.Cut(strings.TrimPrefix(q, "SELECT "), " FROM ")
	for _, f := range strings.Split(fields, ",") {
		if strings.TrimSpace(f) == field {
			return true
		}
	}
	return false
}

func TestWithFilterFields(t *testing.T) {
	for q, want := range map[string]string{
		// Another resource's field is added once, and the resource's own is not needed.
		"SELECT campaign.id, asset.id FROM campaign_asset WHERE campaign.status = 'ENABLED' AND campaign_asset.status != 'REMOVED' AND campaign.status != 'PAUSED' LIMIT 5": "SELECT campaign.id, asset.id, campaign.status FROM campaign_asset WHERE campaign.status = 'ENABLED' AND campaign_asset.status != 'REMOVED' AND campaign.status != 'PAUSED' LIMIT 5",
		// A page address in a value is not a field, a selected segment would split the rows.
		"SELECT campaign.id FROM campaign WHERE campaign.name = 'shop.example.com \\'WHERE asset.id\\'' AND segments.date DURING LAST_30_DAYS AND metrics.clicks > 0": "",
		"SELECT customer.id FROM customer LIMIT 1": "",
	} {
		if want == "" {
			want = q
		}
		if got := withFilterFields(q); got != want {
			t.Errorf("got  %s\nwant %s", got, want)
		}
	}
}

// The live refusals of 2026-12-28: the logos and Google's own pictures of every running campaign.
func TestSentQueriesSelectWhatTheyFilterOn(t *testing.T) {
	var sent []string
	a := adsServer(t, func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Query string `json:"query"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		sent = append(sent, body.Query)
		_, _ = io.WriteString(w, `{"results":[{"campaign":{"id":"2"}}]}`)
	})
	ctx := context.Background()
	if _, err := a.CampaignBrands(ctx, "1", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := a.GeneratedImages(ctx, "1"); err != nil {
		t.Fatal(err)
	}
	if len(sent) != 3 {
		t.Fatalf("%d queries sent: %v", len(sent), sent)
	}
	if !selects(sent[1], "campaign.status") {
		t.Errorf("logos: %s", sent[1])
	}
	if !selects(sent[2], "campaign.status") || !selects(sent[2], "asset_group.status") {
		t.Errorf("Google's pictures: %s", sent[2])
	}
}

// The daily pass reads running campaigns only; a caller made for one campaign reads that one, paused
// or not, and anything that is not a campaign id changes nothing.
func TestForCampaignReadsAPausedCampaign(t *testing.T) {
	var sent []string
	a := adsServer(t, func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Query string `json:"query"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		sent = append(sent, body.Query)
		_, _ = io.WriteString(w, `{"results":[{"campaign":{"id":"7"},"assetGroup":{"id":"44"}}]}`)
	})
	ctx := context.Background()
	read := func(a Ads) []string {
		t.Helper()
		sent = nil
		for name, f := range map[string]func() error{
			"groups":     func() error { _, err := a.AssetGroups(ctx, "1"); return err },
			"links":      func() error { _, err := a.LinkCampaigns(ctx, "1"); return err },
			"brands":     func() error { _, err := a.CampaignBrands(ctx, "1", ""); return err },
			"pictures":   func() error { _, err := a.GeneratedImages(ctx, "1"); return err },
			"signals":    func() error { _, err := a.Signals(ctx, "1", ""); return err },
			"automation": func() error { _, err := a.AutomationSettings(ctx, "1"); return err },
			"pages":      func() error { _, err := a.GroupFinalURLs(ctx, "1"); return err },
		} {
			if err := f(); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
		}
		return sent
	}
	const running, one = "campaign.status = 'ENABLED'", "campaign.id = 7 AND campaign.status IN ('ENABLED','PAUSED')"
	for _, q := range read(a.ForCampaign("7")) {
		if strings.Contains(q, "FROM customer_asset") {
			continue // the account's own links belong to every campaign
		}
		if strings.Contains(q, running) || !strings.Contains(q, one) || !selects(q, "campaign.status") && !strings.Contains(q, "FROM campaign ") {
			t.Errorf("one campaign: %s", q)
		}
	}
	for _, other := range []Ads{a, a.ForCampaign(""), a.ForCampaign("7 OR 1=1")} {
		for _, q := range read(other) {
			if !strings.Contains(q, "FROM customer_asset") && !strings.Contains(q, running) {
				t.Errorf("running campaigns: %s", q)
			}
		}
	}
}

func adsServer(t *testing.T, h http.HandlerFunc) Ads {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return Ads{HTTP: srv.Client(), Base: srv.URL, Version: "v26", AccessToken: "tok"}
}

const concurrent = `{"error":{"message":"Request contains an invalid argument.","details":[{"errors":[{"errorCode":{"databaseError":"CONCURRENT_MODIFICATION"}}]}]}}`

func TestWritesThatMeetAreTriedAgain(t *testing.T) {
	old := writeWaitBase
	writeWaitBase = time.Millisecond
	t.Cleanup(func() { writeWaitBase = old })
	calls := 0
	a := adsServer(t, func(w http.ResponseWriter, _ *http.Request) {
		if calls++; calls < 3 {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, concurrent)
			return
		}
		_, _ = io.WriteString(w, `{"results":[{"resourceName":"customers/1/campaigns/2"}]}`)
	})
	if err := a.RemoveCampaign(context.Background(), "1", "2"); err != nil || calls != 3 {
		t.Fatalf("after %d calls: %v", calls, err)
	}

	// It gives up after maxWriteTries, and any other refusal is never sent again.
	calls = 0
	a = adsServer(t, func(w http.ResponseWriter, _ *http.Request) {
		calls++
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, concurrent)
	})
	var refused *AdsError
	if err := a.RemoveCampaign(context.Background(), "1", "2"); !errors.As(err, &refused) || calls != maxWriteTries {
		t.Fatalf("after %d calls: %v", calls, err)
	}
	calls = 0
	a = adsServer(t, func(w http.ResponseWriter, _ *http.Request) {
		calls++
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, strings.Replace(concurrent, "CONCURRENT_MODIFICATION", "POLICY_ERROR", 1))
	})
	if err := a.RemoveCampaign(context.Background(), "1", "2"); err == nil || calls != 1 {
		t.Fatalf("another refusal: %d calls, %v", calls, err)
	}
}

func TestCampaignStatus(t *testing.T) {
	body := `{"results":[{"campaign":{"id":"2","status":"PAUSED"}}]}`
	a := adsServer(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, body) })
	if st, err := a.CampaignStatus(context.Background(), "1", "2"); err != nil || st != "PAUSED" {
		t.Fatalf("status %q %v", st, err)
	}
	body = `{}`
	if st, err := a.CampaignStatus(context.Background(), "1", "2"); err != nil || st != "REMOVED" {
		t.Fatalf("a campaign Google does not know: %q %v", st, err)
	}
	if _, err := a.CampaignStatus(context.Background(), "1", "2 OR 1=1"); err == nil {
		t.Fatal("only digits may go into the query")
	}
}
