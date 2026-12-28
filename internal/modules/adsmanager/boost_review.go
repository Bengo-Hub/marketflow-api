package adsmanager

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/httpapi"
	"github.com/bengobox/marketflow-api/internal/integrations/meta"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
)

// The boost review (owner, 2026-12-08: the Digitika boost went to all of Kenya, 18 and over, on
// about USD 3 a day, for an in-person class in Kisumu). Before a boost goes out, the Boost dialog
// asks for tips and shows each with its fix, which the owner applies with one click or ignores:
//   - local: the business has a head office city and the audience is whole countries, so the ad is
//     suggested near that city (platform setting ads.meta.local_radius_km, default 45). Since
//     2026-12-28 the dialog and a WhatsApp boost start there, so the tip shows only when the
//     owner chose the whole country;
//   - budget: a leads boost under the daily amount Meta needs to learn (ads.meta.leads_daily_kes,
//     default 650, about USD 5), converted to the ad account's currency;
//   - adults: a lead form collects personal data, so its audience starts at 18 (Meta's lead ads and
//     the Kenya Data Protection Act; a child's data needs a parent's consent).
// Nothing here changes the boost; every tip only proposes.

// Platform settings for the review.
const (
	KeyLocalRadiusKm = "ads.meta.local_radius_km"
	KeyLeadsDailyKES = "ads.meta.leads_daily_kes"
)

// ReviewInput is the boost as the dialog has it now.
type ReviewInput struct {
	AdAccountConnID string         `json:"ad_account_id"`
	Objective       string         `json:"objective"` // whatsapp | leads | traffic
	Countries       []string       `json:"countries"`
	Cities          []meta.GeoCity `json:"cities,omitempty"`
	AgeMin          int            `json:"age_min"`
	Days            int            `json:"days"`
	// Headline is the ad's headline; empty gets a tip.
	Headline string `json:"headline,omitempty"`
	// Message is the primary text, checked against the fold (copyTips).
	Message string `json:"message,omitempty"`
	// Budget is the total in the ad account's currency (major units).
	Budget   float64 `json:"budget"`
	Currency string  `json:"currency"`
	// AssetID is the video being boosted: its brief feeds the suggested headline.
	AssetID string `json:"asset_id,omitempty"`
}

// Tip is one recommendation with the change that applies it.
type Tip struct {
	Code    string         `json:"code"`
	Message string         `json:"message"`
	Apply   map[string]any `json:"apply,omitempty"`
}

// BoostReview handles POST /api/v1/ads/boost-review.
// @Summary Tips for a boost before it goes out
// @Tags Ads
// @Accept json
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Success 200 {object} map[string]interface{}
// @Security bearerAuth
// @Router /ads/boost-review [post]
func (h *Handler) BoostReview(w http.ResponseWriter, r *http.Request) {
	tid, ok := tenantOf(w, r)
	if !ok {
		return
	}
	var in ReviewInput
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&in); err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_request", "invalid body", nil)
		return
	}
	// The written headline may take the writer's whole wait, past the server's write timeout.
	httpapi.AllowLongWork(w, h.headlineWait(r.Context())+localCityWait+10*time.Second)
	httpapi.JSON(w, http.StatusOK, map[string]any{"tips": h.reviewTips(r.Context(), tid, in)})
}

func (h *Handler) reviewTips(ctx context.Context, tid uuid.UUID, in ReviewInput) []Tip {
	tips := []Tip{}
	if t, ok := h.localTip(ctx, tid, in); ok {
		tips = append(tips, t)
	}
	if t, ok := h.budgetTip(ctx, in); ok {
		tips = append(tips, t)
	}
	if in.Objective == "leads" && in.AgeMin < 18 {
		tips = append(tips, Tip{Code: "adults", Apply: map[string]any{"age_min": 18},
			Message: "A sign-up form collects names and phone numbers, so it is shown to adults: 18 and over. Your picture and words can still speak to children and teens; their parents sign up."})
	}
	city := h.homeCity(ctx, tid)
	if strings.TrimSpace(in.Headline) == "" && strings.TrimSpace(in.Message) != "" {
		tip := Tip{Code: "headline"}
		// The headline is written for the owner (headline.go), so the tip carries it to apply.
		if s := h.reviewHeadline(ctx, tid, in); s != "" {
			tip.Apply = map[string]any{"headline": s}
			tip.Message = "Add a headline: the bold line under the video is the second thing people read. Try \"" + s + "\": it names what it is and where, in under 40 characters."
		} else {
			tip.Message = "Add a headline: the bold line under the video is the second thing people read. Name what it is and where"
			if city != "" {
				tip.Message += ", for example \"(what you offer) in " + city + "\""
			}
			tip.Message += ", in under 40 characters."
		}
		tips = append(tips, tip)
	}
	return append(tips, copyTips(in.Message, city)...)
}

// localTip suggests the area around the business's city when the boost reaches whole countries.
func (h *Handler) localTip(ctx context.Context, tid uuid.UUID, in ReviewInput) (Tip, bool) {
	if len(in.Cities) > 0 {
		return Tip{}, false
	}
	country := ""
	if len(in.Countries) == 1 {
		country = in.Countries[0]
	}
	c, ok := h.localCity(ctx, tid, h.homeCity(ctx, tid), in.AdAccountConnID, country)
	if !ok {
		return Tip{}, false
	}
	return Tip{Code: "local", Apply: map[string]any{"cities": []meta.GeoCity{c}},
		Message: fmt.Sprintf("Your business is in %s. Show the ad to people within %d km of %s, so the budget reaches people who can come, not the whole country.", c.Name, c.RadiusKm, c.Name)}, true
}

// DefaultLocalRadiusKm is the area around the business's city when the platform sets none. 45 km
// since 2026-12-28: the owner's Kisumu ad for kids and teens courses brought its good leads there.
// An owner may choose from MinLocalRadiusKm to MaxLocalRadiusKm (owner, same day).
const (
	DefaultLocalRadiusKm = 45
	MinLocalRadiusKm     = 25
	MaxLocalRadiusKm     = 65
)

// localRadius is the radius of an ad near a city: the one chosen, kept within the limits, else the
// platform's default.
func (h *Handler) localRadius(ctx context.Context, chosen int) int {
	if chosen <= 0 {
		chosen = DefaultLocalRadiusKm
		if h.DB != nil {
			if n, err := strconv.Atoi(strings.TrimSpace(svcconfig.Value(ctx, h.DB, uuid.Nil, KeyLocalRadiusKm))); err == nil && n > 0 {
				chosen = n
			}
		}
	}
	return min(max(chosen, MinLocalRadiusKm), MaxLocalRadiusKm)
}

// leadsDailyKES is the daily amount a sign-up ad needs for Meta to learn who signs up.
func (h *Handler) leadsDailyKES(ctx context.Context) int64 {
	if h.DB != nil {
		if n, err := strconv.ParseInt(strings.TrimSpace(svcconfig.Value(ctx, h.DB, uuid.Nil, KeyLeadsDailyKES)), 10, 64); err == nil && n > 0 {
			return n
		}
	}
	return 650
}

// localCityWait bounds the reads behind localCity, so a slow answer never holds the boost dialog.
const localCityWait = 6 * time.Second

// localCity is a city (homeCity) as Meta targets it, with the default radius. False without a city,
// without a usable ad account, or when Meta does not know the place.
func (h *Handler) localCity(ctx context.Context, tid uuid.UUID, city, adAccountConnID, country string) (meta.GeoCity, bool) {
	if city == "" || h.Meta == nil {
		return meta.GeoCity{}, false
	}
	ctx, cancel := context.WithTimeout(ctx, localCityWait)
	defer cancel()
	acc, err := h.account(ctx, tid, adAccountConnID, "meta_ad_account")
	if err != nil {
		return meta.GeoCity{}, false
	}
	token, err := h.token(ctx, acc)
	if err != nil {
		return meta.GeoCity{}, false
	}
	found, err := h.Meta.SearchCities(ctx, token, city, country)
	if err != nil || len(found) == 0 {
		return meta.GeoCity{}, false
	}
	c := bestCity(found, city)
	c.RadiusKm = h.localRadius(ctx, 0)
	return c, true
}

// bestCity is the search result with the city's own name; Meta may list a longer name first.
func bestCity(found []meta.GeoCity, city string) meta.GeoCity {
	for _, c := range found {
		if strings.EqualFold(strings.TrimSpace(c.Name), strings.TrimSpace(city)) {
			return c
		}
	}
	return found[0]
}

// budgetTip suggests the daily amount a leads boost needs for Meta to learn.
func (h *Handler) budgetTip(ctx context.Context, in ReviewInput) (Tip, bool) {
	if in.Objective != "leads" || in.Days <= 0 || in.Budget <= 0 {
		return Tip{}, false
	}
	daily, err := h.budgetIn(ctx, h.leadsDailyKES(ctx), strings.ToUpper(in.Currency))
	if err != nil || daily <= 0 {
		return Tip{}, false
	}
	if in.Budget/float64(in.Days) >= float64(daily) {
		return Tip{}, false
	}
	total := daily * int64(in.Days)
	return Tip{Code: "budget", Apply: map[string]any{"budget": total},
		Message: fmt.Sprintf("Sign-up ads need about %s %d a day for Meta to learn who signs up. At %s %.2f a day this boost may get very few leads. Try %s %d for %d days.",
			strings.ToUpper(in.Currency), daily, strings.ToUpper(in.Currency), in.Budget/float64(in.Days), strings.ToUpper(in.Currency), total, in.Days)}, true
}

// GeoCities handles GET /api/v1/ads/geo/cities?ad_account_id=&q=&country=: the places a boost can
// target, from Meta's targeting search with the ad account's token.
// @Summary Find a city to target
// @Tags Ads
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param q query string true "city name"
// @Param country query string false "two-letter country code"
// @Param ad_account_id query string true "connected Meta ad account id"
// @Success 200 {object} map[string]interface{}
// @Security bearerAuth
// @Router /ads/geo/cities [get]
func (h *Handler) GeoCities(w http.ResponseWriter, r *http.Request) {
	tid, ok := tenantOf(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	if strings.TrimSpace(q.Get("q")) == "" {
		httpapi.JSON(w, http.StatusOK, map[string]any{"cities": []meta.GeoCity{}})
		return
	}
	acc, err := h.account(r.Context(), tid, q.Get("ad_account_id"), "meta_ad_account")
	if err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_account", "choose the ad account first", nil)
		return
	}
	token, err := h.token(r.Context(), acc)
	if err != nil {
		httpapi.Error(w, http.StatusConflict, "not_connected", "reconnect the ad account", nil)
		return
	}
	list, err := h.Meta.SearchCities(r.Context(), token, q.Get("q"), q.Get("country"))
	if err != nil {
		httpapi.Error(w, http.StatusBadGateway, "search_failed", err.Error(), nil)
		return
	}
	httpapi.JSON(w, http.StatusOK, map[string]any{"cities": list})
}

// The text above the fold (owner, 2026-12-08: "apply the F rule"). People scan an ad's first line
// left to right and drop down the left edge, and Meta shows about the first 125 characters of the
// primary text before "See more" (Meta's ad text guidance). So the opening has to carry the hook
// and, for a local business, the place; a first line that runs past the fold gets a tip.
const foldChars = 125

// copyTips checks the primary text's opening.
func copyTips(message, city string) []Tip {
	msg := strings.TrimSpace(message)
	if msg == "" {
		return nil
	}
	first := strings.TrimSpace(strings.SplitN(msg, "\n", 2)[0])
	var tips []Tip
	if len([]rune(first)) > foldChars {
		tips = append(tips, Tip{Code: "fold",
			Message: fmt.Sprintf("The first line is %d characters; Meta shows about %d before \"See more\". Put the hook and the offer in a first line under %d characters.", len([]rune(first)), foldChars, foldChars)})
	}
	if city != "" {
		fold := []rune(msg)
		if len(fold) > foldChars {
			fold = fold[:foldChars]
		}
		if !strings.Contains(strings.ToLower(string(fold)), strings.ToLower(city)) {
			tips = append(tips, Tip{Code: "place",
				Message: fmt.Sprintf("Say %s before \"See more\": people decide in the first line whether the offer is for them, and a local class is only for people who can get there.", city)})
		}
	}
	return tips
}

// adDescription is the owner's description, else the head office address, kept within the length
// Meta shows under the headline (owner, 2026-12-08: the Digitika ad had none until it was typed).
func (h *Handler) adDescription(ctx context.Context, tid uuid.UUID, typed string) string {
	d := strings.TrimSpace(typed)
	if d == "" && h.BusinessAddress != nil {
		d = h.BusinessAddress(ctx, tid)
	}
	if r := []rune(d); len(r) > 120 {
		d = string(r[:120])
	}
	return d
}
