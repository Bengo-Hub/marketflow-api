package adsmanager

import (
	"context"
	"strings"

	"github.com/google/uuid"
	"go.uber.org/zap"
)

// Where the ads of a "Run ads" plan show. The owner's Kisumu ad within 45 km brought its good leads,
// yet the plan neither showed the area nor let anyone choose it (owner, 2026-12-28).
const (
	AreaNear    = "near"    // around the business's head office city; the default when it has one
	AreaCountry = "country" // the whole country
)

// wholeCountry is AreaCountry in the plan's words.
const wholeCountry = "the whole country"

// homeCity is the business's head office city, "" when none is known.
func (h *Handler) homeCity(ctx context.Context, tid uuid.UUID) string {
	if h.BusinessCity == nil {
		return ""
	}
	return strings.TrimSpace(h.BusinessCity(ctx, tid))
}

// runArea is the area a plan uses: near the business's city unless the owner chose the country.
func runArea(choice, city string) string {
	if city == "" || choice == AreaCountry {
		return AreaCountry
	}
	return AreaNear
}

// googleArea sets where the Google campaign shows: the county or city Google knows by the
// business's city, else the country (google.FindPlace says why there is no radius).
func (h *Handler) googleArea(ctx context.Context, pc *planCtx, gt *googleTarget, pp *PlatformPlan) {
	pp.Area = wholeCountry
	if pc.area != AreaNear {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, localCityWait)
	defer cancel()
	place, ok, err := gt.ads.FindPlace(ctx, pc.city, countryCodes(pc.tenant)[0])
	switch {
	case err != nil:
		h.Logger.Warn("google ads area", zap.String("city", pc.city), zap.Error(err))
		pp.Notes = append(pp.Notes, "Google could not look up "+pc.city+" just now, so this plan covers the whole country. Reopen it to try again.")
	case !ok:
		pp.Notes = append(pp.Notes, "Google has no area called "+pc.city+", so the ads show in the whole country.")
	default:
		gt.place = place
		pp.Area = place.Name
	}
}
