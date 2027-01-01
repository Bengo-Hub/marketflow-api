package meta

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
)

// Meta answers in the language of the person who connected the account unless a request names one
// (2026-12-30: Swahili), and some refusals are known only by their words. A lead form takes the same
// parameter as the language of the form, so none is sent there.
func TestChangesAskForEnglishAnswers(t *testing.T) {
	asked := map[string]string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked[r.Method+" "+r.URL.Path] = r.URL.Query().Get("locale")
		_, _ = w.Write([]byte(`{"id":"1","success":true,"effective_status":"WITH_ISSUES","issues_info":[
			{"error_code":1815869,"error_summary":"Ad post is not available","error_message":"The post was removed.","level":"AD"},
			{"error_code":1,"error_summary":"Ad set ended","error_message":"Ad set ended on Monday.","level":"AD_SET"}]}`))
	}))
	defer srv.Close()
	c := NewClient("").WithBaseURL(srv.URL)
	ctx := context.Background()
	if _, err := c.CreateAd(ctx, "tok", "1", "n", "as", "cr"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.CreateLeadForm(ctx, "tok", "77", LeadFormInput{Name: "f", PrivacyURL: "https://shop.example/privacy", Questions: []string{"PHONE"}, FollowUpURL: "https://shop.example/"}); err != nil {
		t.Fatal(err)
	}
	r, err := c.GetAdReview(ctx, "tok", "ad1")
	if err != nil {
		t.Fatal(err)
	}
	for call, want := range map[string]string{"POST /v27.0/act_1/ads": "en_US", "POST /v27.0/77/leadgen_forms": "", "GET /v27.0/ad1": "en_US"} {
		if got, ok := asked[call]; !ok || got != want {
			t.Errorf("%s asked for %q (sent %v), want %q", call, got, ok, want)
		}
	}
	if why := r.Why(); len(why) != 2 || why[0] != "Ad post is not available. The post was removed." || why[1] != "Ad set ended on Monday." {
		t.Errorf("the issues Meta names: %q", why)
	}

	u := &url.URL{Path: "/v27.0/1/ads", RawQuery: "a=b&locale=sw_KE"}
	if inEnglish(u); u.RawQuery != "a=b&locale=sw_KE" {
		t.Errorf("a language that was asked for: %s", u.RawQuery)
	}
}

// Each part of Meta's answer is kept as it came.
func TestTheAnswerIsKeptInItsParts(t *testing.T) {
	err := answerErr(http.StatusBadRequest, []byte(`{"error":{"message":"Invalid parameter","code":100,"error_subcode":1885183,
		"error_user_title":"Budget too low","error_user_msg":"Raise it to KES 140 a day.","fbtrace_id":"AbC1"}}`))
	var ge *GraphError
	if !errors.As(err, &ge) || ge.Code != 100 || ge.Subcode != 1885183 || ge.Title != "Budget too low" || ge.ForPeople != "Raise it to KES 140 a day." || ge.TraceID != "AbC1" ||
		ge.Message != "Invalid parameter: Raise it to KES 140 a day." {
		t.Fatalf("%+v", ge)
	}
}
