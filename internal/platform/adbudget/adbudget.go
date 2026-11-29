// Package adbudget is the one budget check every place that creates or launches paid ads uses
// (owner, 2026-11-29): an ad runs for any number of days but never over its total cap, and every
// selected platform gets at least its lowest daily budget. With more than one platform the check
// is consolidated: the cap must hold every platform's daily budget for every day.
//
// The platform minimums are config, not code: service_config ads.min_daily_budget.<platform> in
// USD (a tenant row overrides the platform row), converted into the plan's currency with the
// treasury rate. Code keeps only the documented fallbacks below.
package adbudget

import (
	"context"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
)

// Platforms the check knows.
const (
	Meta   = "meta"
	Google = "google"
	TikTok = "tiktok"
)

// KeyMinDailyPrefix + platform is the service_config key holding a platform's lowest daily budget
// in USD, e.g. ads.min_daily_budget.google = "5".
const KeyMinDailyPrefix = "ads.min_daily_budget."

// legacyTikTokKey is the older Run ads key for the TikTok minimum; it is read when the new key
// is missing so a value an admin already set keeps working.
const legacyTikTokKey = "run_ads.tiktok_min_daily_usd"

// FallbackMinUSD is what applies when service_config has no row (cmd/seed writes the same):
//   - meta 1: Meta's lowest ad set daily budget for impressions billing in USD; the account's own
//     minimum (Graph API min_daily_budget) is still checked by the boost quote.
//   - google 10: Google publishes no floor; this is MarketFlow's floor (owner 2026-11-29) so a
//     Performance Max campaign can gather data at all. An admin can change it.
//   - tiktok 20: TikTok's ad group daily minimum (TikTok Ads help "About budgets", read
//     2026-11-29); MarketFlow puts the budget on the ad group.
var FallbackMinUSD = map[string]float64{Meta: 1, Google: 10, TikTok: 20}

// Money is an amount in a currency.
type Money struct {
	Amount   float64 `json:"amount"`
	Currency string  `json:"currency"`
}

// KeyFloorPrefix + platform is the service_config key holding a platform's lowest daily budget in
// any currency, as "<amount> <currency>", e.g. ads.min_daily_floor.meta = "300 KES". The check uses
// the highest of this floor, the USD minimum and the ad account's own live minimum (owner,
// 2026-11-29: Meta and TikTok never under KES 300 a day; the platform row is inherited by every
// tenant, and a tenant row overrides it).
const KeyFloorPrefix = "ads.min_daily_floor."

// FallbackFloor applies when service_config has no floor row (cmd/seed writes the same).
var FallbackFloor = map[string]Money{Meta: {300, "KES"}, TikTok: {300, "KES"}}

// FloorKey is the config key of a platform's floor.
func FloorKey(platform string) string { return KeyFloorPrefix + platform }

// ParseMoney reads "300 KES" (or "KES 300"); ok is false for anything else.
func ParseMoney(s string) (Money, bool) {
	f := strings.Fields(strings.ToUpper(strings.TrimSpace(s)))
	if len(f) != 2 {
		return Money{}, false
	}
	a, c := f[0], f[1]
	n, err := strconv.ParseFloat(a, 64)
	if err != nil {
		a, c = f[1], f[0]
		if n, err = strconv.ParseFloat(a, 64); err != nil {
			return Money{}, false
		}
	}
	if n <= 0 || math.IsInf(n, 0) || len(c) != 3 {
		return Money{}, false
	}
	return Money{Amount: n, Currency: c}, true
}

// Floors reads each platform's floor for a tenant (tenant row over platform row over FallbackFloor).
func Floors(ctx context.Context, db *ent.Client, tenantID uuid.UUID) map[string]Money {
	out := map[string]Money{}
	for p, v := range FallbackFloor {
		out[p] = v
	}
	if db == nil {
		return out
	}
	for p := range FallbackMinUSD {
		for _, id := range []uuid.UUID{tenantID, uuid.Nil} {
			if m, ok := ParseMoney(svcconfig.Value(ctx, db, id, FloorKey(p))); ok {
				out[p] = m
				break
			}
			if id == uuid.Nil {
				break
			}
		}
	}
	return out
}

// Key is the config key of a platform's minimum.
func Key(platform string) string { return KeyMinDailyPrefix + platform }

// MinimumsUSD reads each platform's lowest daily budget in USD for a tenant (tenant row over
// platform row over FallbackMinUSD). Unreadable or non-positive values are ignored.
func MinimumsUSD(ctx context.Context, db *ent.Client, tenantID uuid.UUID) map[string]float64 {
	out := map[string]float64{}
	for p, v := range FallbackMinUSD {
		out[p] = v
	}
	if db == nil {
		return out
	}
	// An unreadable tenant value is treated as unset, so the platform's value still applies.
	read := func(key string) (float64, bool) {
		for _, id := range []uuid.UUID{tenantID, uuid.Nil} {
			n, err := strconv.ParseFloat(strings.TrimSpace(svcconfig.Value(ctx, db, id, key)), 64)
			if err == nil && n > 0 && !math.IsInf(n, 0) {
				return n, true
			}
			if id == uuid.Nil {
				break
			}
		}
		return 0, false
	}
	for p := range FallbackMinUSD {
		if n, ok := read(Key(p)); ok {
			out[p] = n
		} else if p == TikTok {
			if n, ok := read(legacyTikTokKey); ok {
				out[p] = n
			}
		}
	}
	return out
}

// Rate is how many units of `to` one unit of `from` buys; ok is false without a rate.
type Rate func(ctx context.Context, from, to string) (float64, bool)

// RateFromKESPer builds a Rate from a "KES per unit" lookup (fxrate.Rates.KESPer).
func RateFromKESPer(kesPer func(ctx context.Context, cur string) (float64, error)) Rate {
	per := func(ctx context.Context, cur string) (float64, bool) {
		cur = strings.ToUpper(strings.TrimSpace(cur))
		if cur == "" || cur == "KES" {
			return 1, true
		}
		if kesPer == nil {
			return 0, false
		}
		r, err := kesPer(ctx, cur)
		if err != nil || r <= 0 || math.IsNaN(r) || math.IsInf(r, 0) {
			return 0, false
		}
		return r, true
	}
	return func(ctx context.Context, from, to string) (float64, bool) {
		if strings.EqualFold(strings.TrimSpace(from), strings.TrimSpace(to)) {
			return 1, true
		}
		a, ok1 := per(ctx, from)
		b, ok2 := per(ctx, to)
		if !ok1 || !ok2 {
			return 0, false
		}
		return a / b, true
	}
}

// Input is one budget to check. Amounts are in Currency.
type Input struct {
	Platforms []string `json:"platforms"`
	Days      int      `json:"days"`
	// Daily is each platform's daily budget; DailyBudget applies to a platform missing from it.
	Daily       map[string]float64 `json:"daily,omitempty"`
	DailyBudget float64            `json:"daily_budget,omitempty"`
	// TotalCap is the most all platforms together may spend; 0 is no cap.
	TotalCap float64 `json:"total_cap"`
	Currency string  `json:"currency"`
	// Floors are each platform's lowest daily budget in their own currency (Floors), and
	// AccountMin an ad account's own live minimum (Meta min_daily_budget). Set by the caller;
	// the check uses the highest of these and the USD minimum.
	Floors     map[string]Money `json:"-"`
	AccountMin map[string]Money `json:"-"`
}

// PlatformResult is one platform's part of the check.
type PlatformResult struct {
	Platform    string  `json:"platform"`
	MinDaily    float64 `json:"min_daily"`
	MinDailyUSD float64 `json:"min_daily_usd"`
	Daily       float64 `json:"daily"`
	DailyOK     bool    `json:"daily_ok"`
	// RecommendedDaily is the daily budget the check suggests: at least the minimum.
	RecommendedDaily float64 `json:"recommended_daily"`
}

// Result is the whole check. Fits is the one switch the action button follows.
type Result struct {
	Currency string           `json:"currency"`
	Days     int              `json:"days"`
	Total    float64          `json:"total"`
	TotalCap float64          `json:"total_cap"`
	Fits     bool             `json:"fits"`
	CapOK    bool             `json:"cap_ok"`
	DailyOK  bool             `json:"daily_ok"`
	Platform []PlatformResult `json:"platforms"`
	// MinCap is the smallest cap that holds every platform's minimum for every day.
	MinCap float64 `json:"min_cap"`
	// RecommendedCap is the cap that holds the recommended daily budgets for every day.
	RecommendedCap float64 `json:"recommended_cap"`
	// MaxDaysAtCap is how many days the cap holds at the minimums (0 when there is no cap or it
	// holds less than one day).
	MaxDaysAtCap int `json:"max_days_at_cap,omitempty"`
	// Problems are plain sentences for the owner; empty when Fits.
	Problems []string `json:"problems"`
	Notes    []string `json:"notes"`
	// RateMissing is true when the USD rate for Currency could not be read; the minimums are
	// then not checked (MinDaily 0) and Notes says so.
	RateMissing bool `json:"rate_missing,omitempty"`
}

// Known reports whether p is a platform the check has a minimum for.
func Known(p string) bool {
	_, ok := FallbackMinUSD[p]
	return ok
}

// Check runs the check. minsUSD is MinimumsUSD; rate converts USD into in.Currency (nil means
// in.Currency is USD or no conversion is possible).
func Check(ctx context.Context, in Input, minsUSD map[string]float64, rate Rate) Result {
	cur := strings.ToUpper(strings.TrimSpace(in.Currency))
	if cur == "" {
		cur = "USD"
	}
	res := Result{Currency: cur, Days: in.Days, TotalCap: roundMoney(max(0, in.TotalCap)), Platform: []PlatformResult{}, Problems: []string{}, Notes: []string{}}
	usdTo := 1.0
	if cur != "USD" {
		ok := false
		if rate != nil {
			usdTo, ok = rate(ctx, "USD", cur)
		}
		if !ok {
			usdTo, res.RateMissing = 0, true
		}
	}
	platforms := normalise(in.Platforms)
	days := in.Days
	if days < 1 {
		res.Problems = append(res.Problems, "Choose how many days the ads run.")
		days = 0
	}
	if len(platforms) == 0 {
		res.Problems = append(res.Problems, "Choose at least one platform.")
	}
	var sumDaily, sumMin, sumRec float64
	res.DailyOK = true
	for _, p := range platforms {
		daily := in.DailyBudget
		if d, ok := in.Daily[p]; ok {
			daily = d
		}
		daily = roundMoney(max(0, daily))
		pr := PlatformResult{Platform: p, MinDailyUSD: minsUSD[p], Daily: daily}
		if usdTo > 0 {
			pr.MinDaily = math.Ceil(minsUSD[p]*usdTo - 1e-9)
		}
		// The floor in its own currency and the account's live minimum raise the minimum.
		for _, m := range []Money{in.Floors[p], in.AccountMin[p]} {
			if m.Amount <= 0 {
				continue
			}
			conv, ok := m.Amount, strings.EqualFold(m.Currency, cur)
			if !ok && rate != nil {
				var r float64
				if r, ok = rate(ctx, m.Currency, cur); ok {
					conv = m.Amount * r
				}
			}
			if ok {
				pr.MinDaily = max(pr.MinDaily, math.Ceil(conv-1e-9))
			}
		}
		pr.DailyOK = daily > 0 && daily >= pr.MinDaily
		pr.RecommendedDaily = max(daily, pr.MinDaily)
		if !pr.DailyOK {
			res.DailyOK = false
			if daily <= 0 {
				res.Problems = append(res.Problems, fmt.Sprintf("Set a daily budget for %s (at least %s a day).", Name(p), money(pr.MinDaily, cur)))
			} else {
				res.Problems = append(res.Problems, fmt.Sprintf("%s needs at least %s a day%s; %s a day is too low.",
					Name(p), money(pr.MinDaily, cur), AboutUSD(cur, pr.MinDailyUSD), money(daily, cur)))
			}
		}
		sumDaily += daily
		sumMin += pr.MinDaily
		sumRec += pr.RecommendedDaily
		res.Platform = append(res.Platform, pr)
	}
	fdays := float64(days)
	res.Total = roundMoney(sumDaily * fdays)
	res.MinCap = roundMoney(sumMin * fdays)
	res.RecommendedCap = roundMoney(sumRec * fdays)
	res.CapOK = res.TotalCap <= 0 || res.Total <= res.TotalCap+1e-9
	if res.TotalCap > 0 && sumMin > 0 {
		res.MaxDaysAtCap = int(math.Floor(res.TotalCap/sumMin + 1e-9))
	}
	if res.TotalCap > 0 && days > 0 && len(platforms) > 0 {
		need := max(res.Total, res.MinCap)
		if need > res.TotalCap+1e-9 {
			res.CapOK = false
			msg := fmt.Sprintf("%d %s at these daily budgets costs %s, over your cap of %s. Raise the cap to at least %s",
				days, plural(days, "day", "days"), money(res.RecommendedCap, cur), money(res.TotalCap, cur), money(res.RecommendedCap, cur))
			if res.MaxDaysAtCap >= 1 && res.MaxDaysAtCap < days {
				msg += fmt.Sprintf(", or run for %d %s", res.MaxDaysAtCap, plural(res.MaxDaysAtCap, "day", "days"))
			}
			res.Problems = append(res.Problems, msg+".")
		}
	}
	if res.RateMissing {
		// A missing rate is passing trouble: the cap is still checked and the platform itself
		// refuses a budget under its minimum, so the check does not block on it.
		res.Notes = append(res.Notes, "The exchange rate from USD to "+cur+" could not be read just now, so the platform minimums were not checked.")
	}
	res.Fits = len(res.Problems) == 0
	return res
}

// AboutUSD is " (about USD n)" for a plan not in USD, and "" for one in USD.
func AboutUSD(cur string, usd float64) string {
	if strings.EqualFold(cur, "USD") || usd <= 0 {
		return ""
	}
	return " (about USD " + trim(usd) + ")"
}

// Name is a platform's name as the owner reads it.
func Name(p string) string {
	switch p {
	case Meta:
		return "Meta"
	case Google:
		return "Google Ads"
	case TikTok:
		return "TikTok"
	}
	return p
}

func normalise(in []string) []string {
	seen := map[string]bool{}
	out := []string{}
	for _, p := range in {
		p = strings.ToLower(strings.TrimSpace(p))
		if Known(p) && !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	order := map[string]int{Meta: 0, Google: 1, TikTok: 2}
	sort.SliceStable(out, func(i, j int) bool { return order[out[i]] < order[out[j]] })
	return out
}

// roundMoney keeps two decimals so float noise never fails a check.
func roundMoney(v float64) float64 { return math.Round(v*100) / 100 }

func money(v float64, cur string) string { return cur + " " + trim(v) }

func trim(v float64) string {
	if v == math.Trunc(v) {
		return strconv.FormatFloat(v, 'f', 0, 64)
	}
	return strconv.FormatFloat(v, 'f', 2, 64)
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}
