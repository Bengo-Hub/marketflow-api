package meta

import (
	"context"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
)

func TestGeoLocations(t *testing.T) {
	if got := geoLocations([]string{"KE"}, nil); !reflect.DeepEqual(got, map[string]any{"countries": []string{"KE"}}) {
		t.Fatalf("countries: %v", got)
	}
	got := geoLocations([]string{"KE"}, []GeoCity{{Key: "1234", Name: "Kisumu", RadiusKm: 5}})
	cities, _ := got["cities"].([]map[string]any)
	if _, has := got["countries"]; has || len(cities) != 1 || cities[0]["key"] != "1234" || cities[0]["radius"] != 10 || cities[0]["distance_unit"] != "kilometer" {
		t.Fatalf("a city replaces the countries and its radius is kept within Meta's range: %v", got)
	}
}

func TestSearchCities(t *testing.T) {
	var q, country, types string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q, country, types = r.URL.Query().Get("q"), r.URL.Query().Get("country_code"), r.URL.Query().Get("location_types")
		_, _ = w.Write([]byte(`{"data":[{"key":"1234","name":"Kisumu","type":"city","region":"Kisumu","country_code":"KE"},{"key":"9","name":"Kisumu County","type":"region"}]}`))
	}))
	defer srv.Close()
	c := NewClient("")
	c.baseURL = srv.URL
	list, err := c.SearchCities(context.Background(), "tok", "Kisumu", "ke")
	if err != nil || len(list) != 1 || list[0].Key != "1234" || q != "Kisumu" || country != "KE" || types != `["city"]` {
		t.Fatalf("list %v err %v q %q country %q types %q", list, err, q, country, types)
	}
}
