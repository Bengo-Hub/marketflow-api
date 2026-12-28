package meta

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestAudienceSize(t *testing.T) {
	var q url.Values
	var path string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q, path = r.URL.Query(), r.URL.Path
		_, _ = w.Write([]byte(`{"data":[{"estimate_ready":true,"estimate_mau_lower_bound":320000,"estimate_mau_upper_bound":380000}]}`))
	}))
	defer srv.Close()
	c := NewClient("")
	c.baseURL = srv.URL
	size, err := c.AudienceSize(context.Background(), "tok", "123", "CONVERSATIONS", nil, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(path, "/act_123/delivery_estimate") || q.Get("optimization_goal") != "CONVERSATIONS" ||
		!strings.Contains(q.Get("targeting_spec"), `"countries":["KE"]`) || strings.Contains(q.Get("targeting_spec"), "age_min") {
		t.Fatalf("path %s query %v", path, q)
	}
	if !size.Ready || size.Low != 320000 || size.High != 380000 {
		t.Fatalf("size = %+v", size)
	}
	// The town with its radius is asked for, as the ad set sends it, never the country beside it.
	if _, err := c.AudienceSize(context.Background(), "tok", "123", "LEAD_GENERATION", []string{"KE"}, []GeoCity{{Key: "9", RadiusKm: 45}}, 18); err != nil {
		t.Fatal(err)
	}
	spec := q.Get("targeting_spec")
	if !strings.Contains(spec, `"radius":45`) || !strings.Contains(spec, `"age_min":18`) || strings.Contains(spec, "countries") {
		t.Fatalf("spec = %s", spec)
	}
}
