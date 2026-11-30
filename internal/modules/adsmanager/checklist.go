package adsmanager

import (
	"fmt"
	"math"
	"strings"

	"github.com/bengobox/marketflow-api/internal/modules/googleads"
	"github.com/bengobox/marketflow-api/internal/platform/adbudget"
	"github.com/bengobox/marketflow-api/internal/platform/runads"
)

// The pre-launch checklist (owner, 2026-11-29): every optimisation MarketFlow applies by default
// when it creates or launches ads, plus the ones that need more budget. A budget item carries the
// new recommended daily budget and total so the owner chooses to include it (the plan's daily
// budget then rises to it) or skip it. Rules and sources: marketflow/docs/guides/ad-optimisation-guide.md.

// Optimisation statuses.
const (
	OptApplied     = "applied"      // MarketFlow sets it on every campaign it creates
	OptNeedsBudget = "needs_budget" // more budget would let it work; the owner includes or skips it
	OptAction      = "action"       // the owner has something to do
	OptInfo        = "info"         // worth knowing; nothing to choose
)

// learningEvents is the number of results the platforms' learning phase looks for in a week
// (Meta: about 50 optimisation events in 7 days; TikTok: 50 conversions; both read 2026-11-29).
const learningEvents = 50

// Optimisation is one checklist line.
type Optimisation struct {
	ID       string `json:"id"`
	Platform string `json:"platform"`
	Title    string `json:"title"`
	Detail   string `json:"detail"`
	Status   string `json:"status"`
	Source   string `json:"source,omitempty"`
	// RecommendedDaily and RecommendedTotal are what including a needs_budget item costs, in the
	// plan's currency; Included is true when the plan's daily budget already reaches it.
	RecommendedDaily int64 `json:"recommended_daily,omitempty"`
	RecommendedTotal int64 `json:"recommended_total,omitempty"`
	Included         bool  `json:"included"`
	// CapNeeded is the total cap the whole plan needs with this included (0 when the plan has no
	// cap or the cap already holds it).
	CapNeeded int64 `json:"cap_needed,omitempty"`
	// Path is a MarketFlow page that fixes an action item.
	Path string `json:"path,omitempty"`
}

// checkIn is what one platform's checklist reads.
type checkIn struct {
	// accountMin is the ad account's own live daily minimum (Meta), for the shared budget check.
	accountMin adbudget.Money
	pp         PlatformPlan
	cur        string
	past       *runads.Past
	googleRec  int64 // Google's own recommended daily budget in the plan currency, 0 for none
	country    string
	headlines  int
	longHeads  int
	descs      int
	pictures   int
	leadMap    bool   // Google Ads: a Lead conversion action is mapped
	objective  string // Meta boost objective
	// tiktokPixel is true when the TikTok ad account has a pixel (api mode only).
	tiktokPixel bool
	// otherTotal is what the plan's other platforms total, so CapNeeded covers the whole plan.
	otherTotal int64
	cap        int64
}

// costPerResult is the past spend per lead or conversion in the plan's currency, 0 without data.
func costPerResult(p *runads.Past) float64 {
	if p == nil || p.Leads <= 0 || p.Spend <= 0 {
		return 0
	}
	return p.Spend / float64(p.Leads)
}

// budgetItem fills the money side of a needs_budget item for a recommended daily amount.
func budgetItem(o Optimisation, in checkIn, daily int64) Optimisation {
	o.Status = OptNeedsBudget
	o.RecommendedDaily = daily
	o.RecommendedTotal = daily * int64(in.pp.Days)
	o.Included = in.pp.Daily >= daily
	if in.cap > 0 && in.otherTotal+o.RecommendedTotal > in.cap {
		o.CapNeeded = in.otherTotal + o.RecommendedTotal
	}
	return o
}

func money(n int64, cur string) string { return cur + " " + commas(n) }

func commas(n int64) string {
	s := fmt.Sprint(n)
	if n < 0 {
		return "-" + commas(-n)
	}
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}

// learningItem is the learning phase line: with a known cost per result, the daily budget that
// reaches 50 results in the first 7 days; without one, what to watch.
func learningItem(in checkIn, platform, source string) Optimisation {
	o := Optimisation{ID: platform + "_learning", Platform: platform, Source: source,
		Title: "Budget for the learning phase"}
	cpr := costPerResult(in.past)
	if cpr <= 0 {
		o.Status = OptInfo
		o.Detail = fmt.Sprintf("%s learns who responds over about %d results in the first week. There are no past results to size this yet, so watch the first week and avoid big edits while it learns.",
			platformName(platform), learningEvents)
		return o
	}
	daily := int64(math.Ceil(cpr * learningEvents / 7))
	o.Detail = fmt.Sprintf("Your past cost per result is about %s, so about %d results in the first 7 days needs about %s a day.",
		money(int64(math.Ceil(cpr)), in.cur), learningEvents, money(daily, in.cur))
	if in.pp.Daily >= daily {
		o.Status, o.Included = OptApplied, true
		o.Detail += " Your daily budget already covers it."
		return o
	}
	return budgetItem(o, in, daily)
}

// checklistFor builds one platform's checklist.
func checklistFor(in checkIn) []Optimisation {
	switch in.pp.Platform {
	case runads.Google:
		return googleChecklist(in)
	case runads.Meta:
		return metaChecklist(in)
	case runads.TikTok:
		return tiktokChecklist(in)
	}
	return nil
}

const (
	srcGoogleRetention = "Google Ads help, About customer retention, and Customer Match list size (read 2026-11-29)"
	srcGooglePMax      = "Google Ads help, Performance Max specs and asset group best practices (read 2026-11-29)"
	srcGoogleLearning  = "Google Ads help, Performance Max optimisation tips: run new campaigns at least six weeks (read 2026-11-29)"
	srcMetaLearning    = "Meta Business Help, About the learning phase: about 50 optimisation events in 7 days (read 2026-11-29)"
	srcTikTokLearning  = "TikTok Ads help, Learning phase FAQs and About budgets (read 2026-11-29)"
)

func googleChecklist(in checkIn) []Optimisation {
	where := in.country
	if where == "" {
		where = "your country"
	}
	out := []Optimisation{
		{ID: "google_acquisition", Platform: runads.Google, Status: OptApplied, Source: srcGoogleRetention,
			Title:  "Reach new and existing customers",
			Detail: "MarketFlow never limits a campaign to lapsed customers. That setting needs a customer list with at least 100 active people, and without it Google does not run the campaign at all."},
		{ID: "google_presence", Platform: runads.Google, Status: OptApplied, Source: srcGooglePMax,
			Title:  "Show ads to people in " + where,
			Detail: "Location is set to people in or regularly in " + where + ", not people elsewhere who only showed interest in it."},
		{ID: "google_maximize_conversions", Platform: runads.Google, Status: OptApplied, Source: srcGooglePMax,
			Title:  "Maximise conversions with a campaign total",
			Detail: "Google bids for the account's conversion goals and paces the confirmed total over the run."},
	}
	if !in.leadMap {
		out = append(out, Optimisation{ID: "google_conversions", Platform: runads.Google, Status: OptAction, Source: srcGooglePMax,
			Title:  "Count MarketFlow leads as conversions",
			Detail: "Map Lead to a conversion action so Google learns from the leads MarketFlow records, not only the account's own goals.",
			Path:   "/settings/integrations"})
	}
	// Ad strength: Google rates an asset group on how many different assets it has.
	var short []string
	if in.headlines < 11 {
		short = append(short, fmt.Sprintf("%d of 11 headlines", in.headlines))
	}
	if in.longHeads < 2 {
		short = append(short, fmt.Sprintf("%d of 2 long headlines", in.longHeads))
	}
	if in.descs < 4 {
		short = append(short, fmt.Sprintf("%d of 4 descriptions", in.descs))
	}
	if in.pictures < 3 {
		short = append(short, fmt.Sprintf("%d brand pictures (more different pictures help)", in.pictures))
	}
	ad := Optimisation{ID: "google_ad_strength", Platform: runads.Google, Source: srcGooglePMax, Title: "Ad strength"}
	if len(short) == 0 {
		ad.Status, ad.Detail = OptApplied, "The ad has the headlines, descriptions and pictures Google recommends."
	} else {
		ad.Status, ad.Path = OptAction, "/settings/marketing-context"
		ad.Detail = "Google rates ads with few assets as Poor and shows them less. This ad has " + strings.Join(short, ", ") +
			". Add more lines to the ad copy (scenes, tagline) and more brand pictures."
	}
	out = append(out, ad)
	if in.googleRec > 0 && in.googleRec > in.pp.Daily {
		o := Optimisation{ID: "google_recommended_budget", Platform: runads.Google, Source: "Google Ads budget recommendation for this account",
			Title:  "Google's recommended budget",
			Detail: fmt.Sprintf("Google recommends %s a day for this campaign. Below it the campaign is limited by budget.", money(in.googleRec, in.cur))}
		out = append(out, budgetItem(o, in, in.googleRec))
	}
	if in.pp.Days < 42 {
		out = append(out, Optimisation{ID: "google_learning", Platform: runads.Google, Status: OptInfo, Source: srcGoogleLearning,
			Title:  "Give Performance Max time to learn",
			Detail: fmt.Sprintf("Google suggests at least six weeks for a new Performance Max campaign; a %d day run ends while it is still learning, so judge it on leads, not on the first days.", in.pp.Days)})
	}
	return out
}

func metaChecklist(in checkIn) []Optimisation {
	out := []Optimisation{
		{ID: "meta_advantage_placements", Platform: runads.Meta, Status: OptApplied, Source: "Meta Marketing API ad set targeting (no placements set means Advantage+ placements)",
			Title:  "Advantage+ placements",
			Detail: "Meta places the ad across Facebook, Instagram, Messenger and Audience Network wherever it costs least."},
		{ID: "meta_lowest_cost", Platform: runads.Meta, Status: OptApplied, Source: "Meta Marketing API bid strategies",
			Title:  "Lowest cost bidding with a lifetime budget",
			Detail: "No bid cap, so Meta can spend the budget, and a lifetime budget keeps the total you confirm."},
		learningItem(in, runads.Meta, srcMetaLearning),
	}
	if in.objective == "traffic" {
		out = append(out, Optimisation{ID: "meta_pixel", Platform: runads.Meta, Status: OptInfo, Source: "Meta Conversions API best practices (read 2026-11-29)",
			Title:  "Meta pixel and Conversions API on your site",
			Detail: "Visits to your link are counted on Meta only. With the pixel and Conversions API on your site Meta can also learn who goes on to enquire or buy."})
	}
	return out
}

func tiktokChecklist(in checkIn) []Optimisation {
	if in.pp.Mode == "api" {
		return tiktokAPIChecklist(in)
	}
	return []Optimisation{
		{ID: "tiktok_adgroup_budget", Platform: runads.TikTok, Status: OptApplied, Source: srcTikTokLearning,
			Title:  "Lifetime budget on the ad group",
			Detail: "The steps put the total on the ad group (at least USD 20 a day there), so the campaign needs no USD 50 campaign budget and the total holds."},
		learningItem(in, runads.TikTok, srcTikTokLearning),
		{ID: "tiktok_smart", Platform: runads.TikTok, Status: OptInfo, Source: srcTikTokLearning,
			Title:  "Automatic targeting and placements",
			Detail: "For a new account choose automatic targeting (or Smart+) and leave the ad group unchanged for the first week, so TikTok can finish learning."},
	}
}

const srcTikTokAPI = "TikTok API for Business v1.3, Create a manual ad group and Create Smart Creative ads (read 2026-12-01)"

// tiktokAPIChecklist is what MarketFlow sets when it creates the TikTok campaign itself.
func tiktokAPIChecklist(in checkIn) []Optimisation {
	out := []Optimisation{
		{ID: "tiktok_adgroup_budget", Platform: runads.TikTok, Status: OptApplied, Source: srcTikTokLearning,
			Title:  "Lifetime budget on the ad group",
			Detail: "MarketFlow puts the whole total on the ad group as a lifetime budget over the run (at least USD 20 a day), with no campaign budget, so TikTok's USD 50 campaign minimum does not apply and the total holds."},
		{ID: "tiktok_placement", Platform: runads.TikTok, Status: OptApplied, Source: srcTikTokAPI,
			Title:  "Automatic placement, no bid cap",
			Detail: "TikTok chooses where the ad shows and bids for clicks to your page at the lowest cost; the ad group is left unchanged in its first week so TikTok can learn."},
		learningItem(in, runads.TikTok, srcTikTokLearning),
	}
	smart := in.pp.SmartCreative != nil && *in.pp.SmartCreative
	o := Optimisation{ID: "tiktok_smart_creative", Platform: runads.TikTok, Source: srcTikTokAPI, Title: "Smart Creative"}
	if smart {
		o.Status, o.Included = OptApplied, true
		o.Detail = "TikTok mixes up to five of your ad's own texts and three calls to action with the video and shows the best mix. It is set when the ad is made and cannot be added later."
	} else {
		o.Status = OptInfo
		o.Detail = "Off: one ad with your headline and one call to action. Switch Smart Creative on before you confirm to let TikTok test your texts; it cannot be added later."
	}
	out = append(out, o)
	if in.tiktokPixel {
		out = append(out, Optimisation{ID: "tiktok_pixel", Platform: runads.TikTok, Status: OptApplied, Source: srcTikTokAPI,
			Title: "TikTok pixel", Detail: "The ad account's pixel tracks what people do on your page after the click."})
	} else {
		out = append(out, Optimisation{ID: "tiktok_pixel", Platform: runads.TikTok, Status: OptAction, Source: srcTikTokAPI, Path: "/settings/ads-setup",
			Title: "Add a TikTok pixel", Detail: "Without a pixel TikTok counts clicks only. The Ads setup page can create one."})
	}
	return out
}

// googleLeadMapped reports whether the plan's Google account maps Lead to a conversion action.
func googleLeadMapped(gt *googleTarget) bool {
	return gt != nil && gt.acc != nil && googleads.MappingOf(gt.acc)["Lead"] != ""
}
