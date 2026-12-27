package google

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The county around a town wins over the town, and a place that only starts with the name, sits in
// another country or was removed is never taken.
func TestFindPlace(t *testing.T) {
	var path, body string
	answer := `{"geoTargetConstantSuggestions":[
		{"reach":"900000","geoTargetConstant":{"id":"1","name":"Kisumu Ndogo","countryCode":"KE","targetType":"City","status":"ENABLED"}},
		{"reach":"310000","geoTargetConstant":{"id":"1009823","name":"Kisumu","countryCode":"KE","targetType":"City","status":"ENABLED"}},
		{"reach":"560000","geoTargetConstant":{"id":"9070290","name":"Kisumu County","countryCode":"KE","targetType":"County","status":"ENABLED"}},
		{"reach":"990000","geoTargetConstant":{"id":"3","name":"Kisumu","countryCode":"TZ","targetType":"City","status":"ENABLED"}},
		{"reach":"990000","geoTargetConstant":{"id":"4","name":"Kisumu","countryCode":"KE","targetType":"Region","status":"REMOVAL_PLANNED"}}]}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		path, body = r.URL.Path, string(b)
		_, _ = w.Write([]byte(answer))
	}))
	defer srv.Close()
	a := Ads{HTTP: srv.Client(), Base: srv.URL, Version: "v26", AccessToken: "t"}
	ctx := context.Background()
	p, ok, err := a.FindPlace(ctx, " Kisumu ", "ke")
	if err != nil || !ok || p.ID != 9070290 || p.Name != "Kisumu County" {
		t.Fatalf("the county: %+v %v %v", p, ok, err)
	}
	if path != "/v26/geoTargetConstants:suggest" || !strings.Contains(body, `"names":["Kisumu"]`) || !strings.Contains(body, `"countryCode":"KE"`) {
		t.Fatalf("asked %s %s", path, body)
	}
	answer = `{}`
	if _, ok, err := a.FindPlace(ctx, "Nowhere", "KE"); ok || err != nil {
		t.Fatalf("an unknown town: %v %v", ok, err)
	}
	path = ""
	if _, ok, _ := a.FindPlace(ctx, "", "KE"); ok || path != "" {
		t.Fatal("no town asks nothing")
	}
}
