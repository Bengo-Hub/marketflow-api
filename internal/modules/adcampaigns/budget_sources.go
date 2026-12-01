package adcampaigns

import (
	"context"
	"fmt"
	"math"
	"net/url"
	"strings"
	"time"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/integrations/google"
	"github.com/bengobox/marketflow-api/internal/integrations/meta"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
)

// Each platform's budget read and write (budget.go; research in plan section "O research").

// --- Google Ads ---

func (s googleSource) ReadBudget(ctx context.Context, acc *ent.ConnectedAccount, ext string) (Budget, error) {
	ads, err := s.ads(ctx, acc)
	if err != nil {
		return Budget{}, err
	}
	info, err := ads.CampaignBudget(ctx, acc.ExternalID, ext)
	if err != nil {
		return Budget{}, err
	}
	now := time.Now().UTC()
	from := now.AddDate(-3, 0, 0)
	if t, err := time.Parse(time.DateOnly, firstN(info.Start, 10)); err == nil && t.After(from) {
		from = t
	}
	b := Budget{Platform: Google, Active: info.Status == "ENABLED", Level: "campaign", SpendFloor: 1, Notes: []string{},
		ManageURL: "https://ads.google.com/aw/campaigns?__e=" + google.CustomerDigits(acc.ExternalID) + "&campaignId=" + url.QueryEscape(ext),
		StartDate: firstN(info.Start, 10), ref: budgetRef{object: info.BudgetResource, period: info.Period}}
	// The account's spend runs a day ahead of UTC in eastern time zones, so the range ends tomorrow.
	if spent, err := ads.CampaignSpend(ctx, acc.ExternalID, ext, from, now.AddDate(0, 0, 1)); err == nil {
		b.Spent, b.SpendKnown = spent, true
	} else {
		b.Notes = append(b.Notes, "Google's spend for this campaign could not be read just now.")
	}
	if info.End != "" && !strings.HasPrefix(info.End, "2037-12-30") {
		b.EndDate = firstN(info.End, 10)
	}
	b.Can.End = true
	if info.Period == "CUSTOM_PERIOD" {
		b.Mode, b.Total, b.Cap, b.CapBy = ModeTotal, info.Total, info.Total, ByPlatform
		b.Can.Cap = true
		b.Notes = append(b.Notes, "This campaign has a total budget: Google spends it by the end date and never more.")
	} else {
		b.Mode, b.Daily = ModeDaily, info.Daily
		b.Can.Daily, b.Can.Cap, b.Can.RemoveCap = !info.Shared, true, true
		b.Notes = append(b.Notes, "Google may spend up to twice the daily budget on a busy day and up to 30.4 times it in a month. "+
			"Google has no total limit for a daily budget campaign, so MarketFlow holds yours. Near the limit it lowers the daily budget to half of what is left, so even a busy day stays within it, and it pauses the campaign when what is left is too little to run on.")
	}
	if info.Shared {
		b.Notes = append(b.Notes, "This budget is shared with other campaigns, so its amount is changed in Google Ads, not here.")
	}
	return b, nil
}

func (s googleSource) WriteBudget(ctx context.Context, acc *ent.ConnectedAccount, ext string, cur Budget, ch BudgetChange) (BudgetChange, error) {
	ads, err := s.ads(ctx, acc)
	if err != nil {
		return BudgetChange{}, err
	}
	held := BudgetChange{}
	if ch.Daily != nil {
		if cur.ref.period != "DAILY" {
			return held, ErrNotNow
		}
		if err := ads.SetBudgetAmount(ctx, acc.ExternalID, cur.ref.object, "DAILY", *ch.Daily); err != nil {
			return held, err
		}
	}
	if ch.Cap != nil {
		if cur.ref.period == "CUSTOM_PERIOD" {
			if err := ads.SetBudgetAmount(ctx, acc.ExternalID, cur.ref.object, "CUSTOM_PERIOD", *ch.Cap); err != nil {
				return held, err
			}
		} else {
			held.Cap = ch.Cap // a daily budget campaign has no total limit on Google
		}
	}
	if ch.EndDate != nil {
		if err := ads.SetCampaignEnd(ctx, acc.ExternalID, ext, strings.TrimSpace(*ch.EndDate)); err != nil {
			return held, err
		}
	}
	return held, nil
}

// --- Meta ---

func (s metaSource) ReadBudget(ctx context.Context, acc *ent.ConnectedAccount, ext string) (Budget, error) {
	tok, err := s.token(ctx, acc)
	if err != nil {
		return Budget{}, err
	}
	cb, err := s.client.ReadCampaignBudget(ctx, tok, ext)
	if err != nil {
		return Budget{}, err
	}
	b := Budget{Platform: Meta, Active: cb.Status == "ACTIVE", SpendFloor: 1.1, Notes: []string{}, StartDate: firstN(cb.StartTime, 10),
		ManageURL: "https://adsmanager.facebook.com/adsmanager/manage/campaigns?act=" + strings.TrimPrefix(acc.ExternalID, "act_") + "&selected_campaign_ids=" + url.QueryEscape(ext)}
	spent, cur, err := s.client.LifetimeSpend(ctx, tok, ext)
	if err == nil {
		b.Spent, b.SpendKnown = spent, true
	} else {
		b.Notes = append(b.Notes, "Meta's spend for this campaign could not be read just now.")
	}
	b.ref.tz = "+0000"
	if lim, err := s.client.ReadAccountLimits(ctx, tok, acc.ExternalID); err == nil {
		if lim.Currency != "" {
			cur = lim.Currency
		}
		b.ref.tz = tzOffset(lim.TimezoneOffsetUTC)
		b.MinPlatformCap = meta.Num(lim.MinCampaignCap) / meta.Offset(cur)
	}
	if cur == "" {
		cur, _ = acc.Metadata["currency"].(string)
	}
	b.Currency = cur
	off := meta.Offset(cur)
	b.ref.offset = off
	var live, budgeted []meta.AdSetBudget
	for _, a := range cb.AdSets.Data {
		if a.Status == "DELETED" || a.Status == "ARCHIVED" {
			continue
		}
		live = append(live, a)
		b.ref.adsets = append(b.ref.adsets, a.ID)
		if meta.Num(a.DailyBudget) > 0 || meta.Num(a.LifetimeBudget) > 0 {
			budgeted = append(budgeted, a)
		}
		if meta.Num(a.LifetimeBudget) > 0 {
			b.ref.lifeSet = true
		}
	}
	switch {
	case meta.Num(cb.DailyBudget) > 0:
		b.Level, b.Mode, b.Daily, b.ref.object = "campaign", ModeDaily, meta.Num(cb.DailyBudget)/off, cb.ID
	case meta.Num(cb.LifetimeBudget) > 0:
		b.Level, b.Mode, b.Total, b.ref.object = "campaign", ModeTotal, meta.Num(cb.LifetimeBudget)/off, cb.ID
	case len(budgeted) == 1:
		a := budgeted[0]
		b.Level, b.ref.object = "ad_set", a.ID
		if meta.Num(a.LifetimeBudget) > 0 {
			b.Mode, b.Total = ModeTotal, meta.Num(a.LifetimeBudget)/off
		} else {
			b.Mode, b.Daily = ModeDaily, meta.Num(a.DailyBudget)/off
		}
	default:
		b.Level, b.Mode = "ad_set", ModeNone
		if len(budgeted) > 1 {
			b.Notes = append(b.Notes, fmt.Sprintf("%d ad sets each have their own budget; change those in Ads Manager. The total limit and end date apply to all of them.", len(budgeted)))
		}
	}
	if sc := meta.Num(cb.SpendCap); sc > 0 && strings.TrimSpace(cb.SpendCap) != meta.NoSpendCap {
		b.PlatformCap = sc / off
	}
	if b.Total > 0 {
		b.Cap, b.CapBy = b.Total, ByPlatform
	}
	if b.PlatformCap > 0 && (b.Cap <= 0 || b.PlatformCap < b.Cap) {
		b.Cap, b.CapBy = b.PlatformCap, ByPlatform
	}
	b.Can.Daily = b.Mode == ModeDaily
	b.Can.Cap, b.Can.RemoveCap = true, b.Mode != ModeTotal
	// The end is each ad set's end time; the latest is the campaign's, none if one runs on.
	b.Can.End = len(live) > 0 && len(live) <= 25
	end, open := "", len(live) == 0
	for _, a := range live {
		if a.EndTime == "" || strings.HasPrefix(a.EndTime, "1970") {
			open = true
			continue
		}
		if d := firstN(a.EndTime, 10); d > end {
			end = d
		}
	}
	if !open {
		b.EndDate = end
	} else if len(live) == 0 && cb.StopTime != "" {
		b.EndDate = firstN(cb.StopTime, 10)
	}
	if b.MinPlatformCap > 0 && b.Mode != ModeTotal {
		b.Notes = append(b.Notes, fmt.Sprintf("Meta keeps a spending limit of %s %s or more itself; a lower limit is held by MarketFlow, which keeps the daily budget under what is left of it and pauses the campaign before the spend can go over.",
			b.Currency, trimMoney(b.MinPlatformCap)))
	}
	b.Notes = append(b.Notes, "Meta lets a budget change at most 4 times an hour, and a new budget must stay 10% above what was spent.")
	return b, nil
}

// tzOffset turns Meta's timezone_offset_hours_utc (3, 5.5, -4) into "+0300".
func tzOffset(h float64) string {
	sign := "+"
	if h < 0 {
		sign, h = "-", -h
	}
	mins := int(math.Round(h * 60))
	return fmt.Sprintf("%s%02d%02d", sign, mins/60, mins%60)
}

func (s metaSource) WriteBudget(ctx context.Context, acc *ent.ConnectedAccount, ext string, cur Budget, ch BudgetChange) (BudgetChange, error) {
	tok, err := s.token(ctx, acc)
	if err != nil {
		return BudgetChange{}, err
	}
	held := BudgetChange{}
	off := cur.ref.offset
	if off <= 0 {
		off = 100
	}
	units := func(v float64) int64 { return int64(math.Round(v * off)) }
	if ch.Daily != nil {
		if cur.Mode != ModeDaily || cur.ref.object == "" {
			return held, ErrNotNow
		}
		if err := s.client.UpdateBudget(ctx, tok, cur.ref.object, meta.BudgetUpdate{DailyBudget: units(*ch.Daily)}); err != nil {
			return held, err
		}
	}
	if ch.Cap != nil {
		v := *ch.Cap
		switch {
		case cur.Mode == ModeTotal:
			// The lifetime budget is the limit.
			if err := s.client.UpdateBudget(ctx, tok, cur.ref.object, meta.BudgetUpdate{LifetimeBudget: units(v)}); err != nil {
				return held, err
			}
		case v == 0:
			if cur.PlatformCap > 0 {
				if err := s.client.UpdateBudget(ctx, tok, ext, meta.BudgetUpdate{SpendCap: meta.NoSpendCap}); err != nil {
					return held, err
				}
			}
			held.Cap = ch.Cap // and nothing held by MarketFlow either
		case cur.MinPlatformCap > 0 && v >= cur.MinPlatformCap:
			if err := s.client.UpdateBudget(ctx, tok, ext, meta.BudgetUpdate{SpendCap: fmt.Sprintf("%d", units(v))}); err != nil {
				return held, err
			}
		default:
			// Under Meta's lowest spending limit (or the limit could not be read): MarketFlow holds
			// it, and a higher spend_cap left on the campaign stays as a backstop.
			held.Cap = ch.Cap
		}
	}
	if ch.EndDate != nil {
		d := strings.TrimSpace(*ch.EndDate)
		end := "0" // runs on (only for daily budgets; the check refuses it for lifetime ones)
		if d != "" {
			end = d + "T23:59:59" + cur.ref.tz
		}
		for _, id := range cur.ref.adsets {
			if err := s.client.UpdateBudget(ctx, tok, id, meta.BudgetUpdate{EndTime: end}); err != nil {
				return held, err
			}
		}
	}
	return held, nil
}

// --- TikTok ---

func (s tiktokSource) guided(ctx context.Context, acc *ent.ConnectedAccount) bool {
	return !strings.EqualFold(strings.TrimSpace(svcconfig.Value(ctx, s.db, acc.TenantID, KeyTikTokMode)), "api")
}

// tiktokSteps are the Ads Manager steps for a budget change MarketFlow cannot make.
var tiktokSteps = []string{
	"Open the campaign in TikTok Ads Manager with the button below.",
	"Open its ad group and choose Edit, then Budget and schedule.",
	"Change the budget or the end date and choose Publish.",
	"Come back here: the card reads the new values within a minute.",
}

func (s tiktokSource) ReadBudget(ctx context.Context, acc *ent.ConnectedAccount, ext string) (Budget, error) {
	tok, err := s.token(ctx, acc)
	if err != nil {
		return Budget{}, err
	}
	camp, err := s.client.Campaign(ctx, tok, acc.ExternalID, ext)
	if err != nil {
		return Budget{}, err
	}
	groups, err := s.client.AdGroupBudgets(ctx, tok, acc.ExternalID, ext)
	if err != nil {
		return Budget{}, err
	}
	b := Budget{Platform: TikTok, Active: camp.OperationStatus == "ENABLE", SpendFloor: 1.05, Notes: []string{}, StartDate: firstN(camp.CreateTime, 10),
		ManageURL: "https://ads.tiktok.com/i18n/perf/campaign?aadvid=" + url.QueryEscape(acc.ExternalID) + "&keyword=" + url.QueryEscape(ext)}
	b.Currency, _ = acc.Metadata["currency"].(string)
	now := time.Now().UTC()
	from := now.AddDate(0, 0, -364)
	if t, err := time.Parse(time.DateOnly, firstN(camp.CreateTime, 10)); err == nil && t.After(from) {
		from = t
	}
	if rep, err := s.client.CampaignReport(ctx, acc.ExternalID, tok, from, now, false, ext); err == nil {
		for _, r := range rep {
			b.Spent += r.Spend
		}
		b.SpendKnown = true
	} else {
		b.Notes = append(b.Notes, "TikTok's spend could not be read (it needs the Reporting permission), so MarketFlow cannot hold a limit for this campaign yet.")
	}
	var live []int
	for i, g := range groups {
		if g.OperationStatus != "DELETE" {
			live = append(live, i)
		}
	}
	switch {
	case camp.BudgetMode == "BUDGET_MODE_TOTAL":
		b.Level, b.Mode, b.Total, b.ref.object = "campaign", ModeTotal, camp.Budget, camp.ID
	case camp.BudgetMode == "BUDGET_MODE_DAY":
		b.Level, b.Mode, b.Daily, b.ref.object = "campaign", ModeDaily, camp.Budget, camp.ID
	case len(live) == 1:
		g := groups[live[0]]
		b.Level, b.ref.object = "ad_group", g.ID
		if g.BudgetMode == "BUDGET_MODE_TOTAL" {
			b.Mode, b.Total = ModeTotal, g.Budget
		} else {
			b.Mode, b.Daily = ModeDaily, g.Budget
		}
	default:
		b.Level, b.Mode = "ad_group", ModeNone
		if len(live) > 1 {
			b.Notes = append(b.Notes, fmt.Sprintf("%d ad groups each have their own budget; change those in TikTok Ads Manager.", len(live)))
		}
	}
	if b.Total > 0 {
		b.Cap, b.CapBy = b.Total, ByPlatform
	}
	end, open := "", len(live) == 0
	for _, i := range live {
		g := groups[i]
		if g.ScheduleType != "SCHEDULE_START_END" || g.ScheduleEnd == "" {
			open = true
			continue
		}
		if d := firstN(g.ScheduleEnd, 10); d > end {
			end = d
		}
	}
	if !open {
		b.EndDate = end
	}
	b.Guided = s.guided(ctx, acc)
	b.Can.Daily = !b.Guided && b.Mode == ModeDaily
	b.Can.Cap, b.Can.RemoveCap = b.SpendKnown || b.Mode == ModeTotal, b.Mode != ModeTotal
	b.Can.End = true
	if b.Guided {
		b.Steps = tiktokSteps
		b.Notes = append(b.Notes, "TikTok budgets are changed in Ads Manager until TikTok approves MarketFlow's app. A lower limit or an earlier end is still held here: MarketFlow pauses the campaign when it is reached, as it cannot lower the budget for you until the app is approved.")
	}
	b.Notes = append(b.Notes, "An earlier end is held by MarketFlow (it pauses the campaign at the end of that day); a later one is set in TikTok Ads Manager.")
	return b, nil
}

func (s tiktokSource) WriteBudget(ctx context.Context, acc *ent.ConnectedAccount, ext string, cur Budget, ch BudgetChange) (BudgetChange, error) {
	tok, err := s.token(ctx, acc)
	if err != nil {
		return BudgetChange{}, err
	}
	held := BudgetChange{}
	set := func(v float64) error {
		if cur.Level == "campaign" {
			return s.client.UpdateCampaignBudget(ctx, tok, acc.ExternalID, cur.ref.object, v)
		}
		return s.client.UpdateAdGroupBudget(ctx, tok, acc.ExternalID, cur.ref.object, v)
	}
	if ch.Daily != nil {
		if cur.Guided {
			return held, refuse("guided", tiktokSteps...)
		}
		if cur.Mode != ModeDaily || cur.ref.object == "" {
			return held, ErrNotNow
		}
		if err := set(*ch.Daily); err != nil {
			return held, err
		}
	}
	if ch.Cap != nil {
		v := *ch.Cap
		switch {
		case cur.Mode == ModeTotal && !cur.Guided:
			if err := set(v); err != nil {
				return held, err
			}
		case cur.Mode == ModeTotal && v > cur.Total:
			return held, refuse("guided", append([]string{"TikTok's lifetime budget is the most this campaign can spend; raise it in Ads Manager."}, tiktokSteps...)...)
		default:
			held.Cap = ch.Cap
		}
	}
	if ch.EndDate != nil {
		d := strings.TrimSpace(*ch.EndDate)
		if d != "" && d == tiktokEnd(cur) {
			d = "" // back to TikTok's own end: nothing left to hold
		}
		held.EndDate = &d
	}
	return held, nil
}

func firstN(s string, n int) string {
	if len(s) < n {
		return s
	}
	return s[:n]
}
