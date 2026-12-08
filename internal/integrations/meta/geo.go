package meta

import (
	"context"
	"fmt"
	"net/url"
	"strings"
)

// City targeting for boosts (owner, 2026-12-08: the Digitika boost reached all of Kenya for a class
// held in Kisumu). Meta targets a city by its key with a radius (marketing-api targeting basic:
// geo_locations.cities [{key, radius, distance_unit}]), and the key comes from the targeting
// search (GET /search?type=adgeolocation&location_types=["city"]).

// GeoCity is one targetable city.
type GeoCity struct {
	Key     string `json:"key"`
	Name    string `json:"name"`
	Region  string `json:"region,omitempty"`
	Country string `json:"country_code,omitempty"`
	// RadiusKm is the radius around the city (Meta takes 10 to 80 km for a city; 0 sends none).
	RadiusKm int `json:"radius_km,omitempty"`
}

// CityRadius keeps a radius inside the range Meta takes for a city.
func CityRadius(km int) int {
	switch {
	case km <= 0:
		return 0
	case km < 10:
		return 10
	case km > 80:
		return 80
	}
	return km
}

// SearchCities finds targetable cities by name, within a country when country is set.
func (c *Client) SearchCities(ctx context.Context, token, q, country string) ([]GeoCity, error) {
	q = strings.TrimSpace(q)
	if q == "" {
		return nil, fmt.Errorf("meta city search: a name is required")
	}
	v := url.Values{"type": {"adgeolocation"}, "location_types": {`["city"]`}, "q": {q}, "limit": {"10"}, "access_token": {token}}
	if country != "" {
		v.Set("country_code", strings.ToUpper(country))
	}
	var out struct {
		Data []struct {
			Key         string `json:"key"`
			Name        string `json:"name"`
			Region      string `json:"region"`
			CountryCode string `json:"country_code"`
			Type        string `json:"type"`
		} `json:"data"`
	}
	if err := c.getJSON(ctx, "/search?"+v.Encode(), &out); err != nil {
		return nil, fmt.Errorf("meta city search: %w", err)
	}
	list := make([]GeoCity, 0, len(out.Data))
	for _, d := range out.Data {
		if d.Type != "" && d.Type != "city" {
			continue
		}
		list = append(list, GeoCity{Key: d.Key, Name: d.Name, Region: d.Region, Country: d.CountryCode})
	}
	return list, nil
}

// geoLocations is the ad set's geo_locations: the cities with their radius when there are any
// (a city inside a listed country would overlap, which Meta refuses), else the countries.
func geoLocations(countries []string, cities []GeoCity) map[string]any {
	if len(cities) == 0 {
		return map[string]any{"countries": countries}
	}
	list := make([]map[string]any, 0, len(cities))
	for _, c := range cities {
		e := map[string]any{"key": c.Key}
		if r := CityRadius(c.RadiusKm); r > 0 {
			e["radius"], e["distance_unit"] = r, "kilometer"
		}
		list = append(list, e)
	}
	return map[string]any{"cities": list}
}
