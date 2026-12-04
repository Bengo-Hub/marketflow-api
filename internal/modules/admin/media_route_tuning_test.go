package admin

import (
	"errors"
	"slices"
	"testing"
)

func TestPlanRoutePatchTuning(t *testing.T) {
	// A cap and a flag are saved; bad values are refused.
	set, _, err := planRoutePatch(map[string]string{
		routeTimeoutPrefix + "fal/seedream-v5-lite":     "150",
		routeFallbackPrefix + "higgsfield/recraft-v4.1": "TRUE",
	}, nil, nil, nil)
	if err != nil || set[routeTimeoutPrefix+"fal/seedream-v5-lite"] != "150" || set[routeFallbackPrefix+"higgsfield/recraft-v4.1"] != "true" {
		t.Fatalf("set=%v err=%v", set, err)
	}
	for _, bad := range []map[string]string{
		{routeTimeoutPrefix + "fal/seedream-v5-lite": "5"},
		{routeTimeoutPrefix + "fal/seedream-v5-lite": "soon"},
		{routeFallbackPrefix + "fal/seedream-v5-lite": "maybe"},
		{routeTimeoutPrefix + "fal/unknown-route": "60"},
	} {
		if _, _, err := planRoutePatch(bad, nil, nil, nil); !errors.Is(err, errRouteValue) {
			t.Fatalf("%v: want errRouteValue, got %v", bad, err)
		}
	}

	// A model change on the standard poster tier clears that route's tuning.
	routes := map[string]string{
		"media.route.poster_standard":                "bytedance/seedream/v5/lite/text-to-image",
		routeTimeoutPrefix + "fal/seedream-v5-lite":  "150",
		routeFallbackPrefix + "fal/seedream-v5-lite": "false",
	}
	_, del, err := planRoutePatch(map[string]string{"media.route.poster_standard": "bytedance/seedream/v6/lite/text-to-image"}, routes, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(del, routeTimeoutPrefix+"fal/seedream-v5-lite") || !slices.Contains(del, routeFallbackPrefix+"fal/seedream-v5-lite") {
		t.Fatalf("model change should reset tuning, del=%v", del)
	}

	// The same patch may set a new cap on purpose; that one is kept.
	set, del, err = planRoutePatch(map[string]string{
		"media.route.poster_standard":               "bytedance/seedream/v6/lite/text-to-image",
		routeTimeoutPrefix + "fal/seedream-v5-lite": "200",
	}, routes, nil, nil)
	if err != nil || set[routeTimeoutPrefix+"fal/seedream-v5-lite"] != "200" || slices.Contains(del, routeTimeoutPrefix+"fal/seedream-v5-lite") {
		t.Fatalf("set=%v del=%v err=%v", set, del, err)
	}
}
