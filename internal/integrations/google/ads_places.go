package google

import (
	"context"
	"fmt"
	"net/http"
	"strings"
)

// Place is an area Google Ads targets by its own id (a geo target constant).
type Place struct {
	ID    int64
	Name  string // "Kisumu County"
	Type  string // "County", "City", "Region"
	Reach int64  // people Google estimates it reaches there
}

// placeSuffixes are the words Google puts after a town's name for the area around it.
var placeSuffixes = []string{"", " county", " city", " region", " province", " district", " state"}

// FindPlace returns the area of one country that carries the town's name, the widest when there
// are several ("Kisumu County" before "Kisumu"); ok is false when Google knows none.
//
// Performance Max takes no radius: Google's list of its campaign criteria has LOCATION but not
// PROXIMITY (developers.google.com/google-ads/api/performance-max/create-campaign-criteria, read
// 2026-12-28), so the county around a town stands in for the kilometres Meta takes.
func (a Ads) FindPlace(ctx context.Context, name, country string) (Place, bool, error) {
	name, country = strings.TrimSpace(name), strings.ToUpper(strings.TrimSpace(country))
	if name == "" || country == "" {
		return Place{}, false, nil
	}
	body := map[string]any{"locale": "en", "countryCode": country, "locationNames": map[string]any{"names": []string{name}}}
	var out struct {
		Suggestions []struct {
			Reach  any `json:"reach"` // int64 sent as a JSON string
			Target struct {
				ID      any    `json:"id"`
				Name    string `json:"name"`
				Country string `json:"countryCode"`
				Type    string `json:"targetType"`
				Status  string `json:"status"`
			} `json:"geoTargetConstant"`
		} `json:"geoTargetConstantSuggestions"`
	}
	if err := a.do(ctx, http.MethodPost, "/geoTargetConstants:suggest", body, &out); err != nil {
		return Place{}, false, fmt.Errorf("google ads places: %w", err)
	}
	var best Place
	for _, s := range out.Suggestions {
		t := s.Target
		id := int64Of(t.ID)
		if id <= 0 || !strings.EqualFold(t.Country, country) || (t.Status != "" && t.Status != "ENABLED") || !carriesName(t.Name, name) {
			continue
		}
		if p := (Place{ID: id, Name: t.Name, Type: t.Type, Reach: int64Of(s.Reach)}); best.ID == 0 || p.Reach > best.Reach {
			best = p
		}
	}
	return best, best.ID > 0, nil
}

// carriesName says whether an area is the town itself or the area named after it, so "Kisumu"
// never matches "Kisumu Ndogo".
func carriesName(area, town string) bool {
	area, town = strings.ToLower(strings.TrimSpace(area)), strings.ToLower(town)
	for _, s := range placeSuffixes {
		if area == town+s {
			return true
		}
	}
	return false
}
