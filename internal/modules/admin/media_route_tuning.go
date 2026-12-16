package admin

import (
	"fmt"
	"strconv"
	"strings"
)

// Media route tuning (owner, 2026-12-05): each media route's time cap and whether it waits behind
// the other routes as a fallback are settings in the same media/routes row as the route models,
// one key per marketflow-ai route key:
//
//	media.route.timeout_s.<route>  seconds one attempt may take (10 to 900)
//	media.route.fallback.<route>   "true" or "false"
//
// A key that is not set runs marketflow-ai's code default (route_tuning.go there), and the ai also
// raises a cap to twice the time it measures on the current model. When a tier's model changes,
// by the owner's pick or by Sync models moving it to a newer version, that route's two keys are
// deleted with it, so the fallback criteria start again from the defaults for the new model.
const (
	routeTimeoutPrefix  = "media.route.timeout_s."
	routeFallbackPrefix = "media.route.fallback."
	minRouteTimeoutS    = 10
	maxRouteTimeoutS    = 900
)

// TunableRoute is one marketflow-ai media route the console may tune.
type TunableRoute struct {
	Route string `json:"route"`
	Label string `json:"label"`
	// Slot is the model tier key whose change resets this route's tuning ("" when the route has
	// no configurable model).
	Slot string `json:"slot,omitempty"`
	// DefaultTimeoutS and DefaultFallback are marketflow-ai's code defaults, shown in the console;
	// the ai, not this list, decides what runs when no key is set.
	DefaultTimeoutS int  `json:"default_timeout_s"`
	DefaultFallback bool `json:"default_fallback"`
}

// TunableRoutes are the routes with a time cap and fallback flag in the console.
var TunableRoutes = []TunableRoute{
	{Route: "fal/seedream-v5-lite", Label: "Poster image (standard)", Slot: "media.route.poster_standard", DefaultTimeoutS: 150},
	{Route: "fal/nano-banana-2", Label: "Poster image (standard, second)", DefaultTimeoutS: 120},
	{Route: "fal/nano-banana-pro", Label: "Poster image (premium)", Slot: "media.route.poster_premium", DefaultTimeoutS: 180},
	{Route: "higgsfield/recraft-v4.1", Label: "Poster image (text only fallback)", DefaultTimeoutS: 90, DefaultFallback: true},
	{Route: "fal/hailuo-2.3-fast", Label: "Video clip (standard)", Slot: "media.route.video_standard", DefaultTimeoutS: 360},
	{Route: "fal/kling-v3-pro", Label: "Video clip (premium)", Slot: "media.route.video_premium", DefaultTimeoutS: 360, DefaultFallback: true},
	{Route: "fal/minimax-h3-max-turbo", Label: "Video clip (standard fallback, H3 Max Turbo)", DefaultTimeoutS: 360, DefaultFallback: true},
	{Route: "fal/minimax-h3", Label: "Video clip (premium fallback, H3)", DefaultTimeoutS: 480, DefaultFallback: true},
	{Route: "fal/veed-fabric", Label: "Presenter (standard)", Slot: "media.route.presenter_fabric", DefaultTimeoutS: 600},
}

func tunableRoute(route string) (TunableRoute, bool) {
	for _, t := range TunableRoutes {
		if t.Route == route {
			return t, true
		}
	}
	return TunableRoute{}, false
}

// tuningKey reports whether k is a route tuning key, with its route and kind (timeout or fallback).
func tuningKey(k string) (route, kind string, ok bool) {
	switch {
	case strings.HasPrefix(k, routeTimeoutPrefix):
		route, kind = strings.TrimPrefix(k, routeTimeoutPrefix), "timeout"
	case strings.HasPrefix(k, routeFallbackPrefix):
		route, kind = strings.TrimPrefix(k, routeFallbackPrefix), "fallback"
	default:
		return "", "", false
	}
	_, known := tunableRoute(route)
	return route, kind, known
}

// checkTuningValue refuses a cap out of range or a flag that is not true or false.
func checkTuningValue(kind, v string) error {
	if kind == "timeout" {
		n, err := strconv.Atoi(v)
		if err != nil || n < minRouteTimeoutS || n > maxRouteTimeoutS {
			return fmt.Errorf("%w: a time cap is a whole number of seconds from %d to %d", errRouteValue, minRouteTimeoutS, maxRouteTimeoutS)
		}
		return nil
	}
	switch strings.ToLower(v) {
	case "true", "false":
		return nil
	}
	return fmt.Errorf("%w: a fallback flag is true or false", errRouteValue)
}

// tuningResetKeys are the tuning keys a model change on slot clears.
func tuningResetKeys(slot string) []string {
	var out []string
	for _, t := range TunableRoutes {
		if t.Slot == slot {
			out = append(out, routeTimeoutPrefix+t.Route, routeFallbackPrefix+t.Route)
		}
	}
	return out
}

// RouteTuningRow is one tunable route in the GET reply: the saved values ("" when the default runs).
type RouteTuningRow struct {
	TunableRoute
	TimeoutS string `json:"timeout_s"`
	Fallback string `json:"fallback"`
}

func routeTuningRows(routes map[string]string) []RouteTuningRow {
	out := make([]RouteTuningRow, 0, len(TunableRoutes))
	for _, t := range TunableRoutes {
		out = append(out, RouteTuningRow{TunableRoute: t, TimeoutS: routes[routeTimeoutPrefix+t.Route], Fallback: routes[routeFallbackPrefix+t.Route]})
	}
	return out
}
