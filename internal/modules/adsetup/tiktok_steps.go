package adsetup

import (
	"context"
	"net/url"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/platform/adtier"
)

// TikTok improvements (owner, 2026-12-07; growth plan Phase 2): links and steps only. TikTok's help
// pages say Smart Creative can be set through the API (help page updated November 2025) but its
// Marketing API reference names no field for an existing ad, and the account's Budget Manager
// limit has no API at all (help page updated July 2026). So the panel lists them as steps with a
// link into the right advertiser in TikTok Ads Manager; nothing on TikTok is changed. Each step is
// logged once per advertiser and goes when dismissed. Gated like the others (adtier.AutoOptimise).

// KindTikTokStep is a TikTok step for the owner.
const KindTikTokStep = "tiktok_step"

// tiktokAdsManager opens TikTok Ads Manager on the advertiser.
func tiktokAdsManager(advertiserID, path string) string {
	return "https://ads.tiktok.com/i18n/" + path + "?aadvid=" + url.QueryEscape(advertiserID)
}

// runTikTok logs the TikTok steps the business has not decided on yet.
func (o *AutoOptimiser) runTikTok(ctx context.Context, a *ent.ConnectedAccount) error {
	if !o.has(ctx, a, adtier.AutoOptimise) {
		return nil
	}
	steps := []Change{{
		Key:   "tiktok_step:budget_manager",
		Title: "Set a spending limit for the whole TikTok ad account",
		Points: []string{"TikTok lets you cap what the account spends a day or in total in Budget Manager; " +
			"MarketFlow cannot set it, because TikTok has no API for it."},
		Steps: []string{"Open TikTok Ads Manager with the link below.", "Go to Tools, then Billing and Payment, then Budget.",
			"Press Edit, choose a daily or total limit that matches what you plan to spend, and save."},
		Links: []Link{{Label: "Open TikTok Ads Manager", URL: tiktokAdsManager(a.ExternalID, "perf/campaign")}},
	}}
	if on(ctx, o.H.DB, a.TenantID, KeyTikTokSmart) {
		steps = append(steps, Change{
			Key:   "tiktok_step:smart_creative",
			Title: "Turn on Smart Creative for ads you made in TikTok Ads Manager",
			Points: []string{"Smart Creative mixes your videos, texts and calls to action into new combinations and shows more of the ones that work. " +
				"MarketFlow's own TikTok ads follow your Smart Creative choice in Ads setup; ads made in Ads Manager need it turned on there."},
			Steps: []string{"Open TikTok Ads Manager with the link below and pick the campaign.",
				"Open the ad, find Smart Creative (or Automate creative optimization) and turn it on.",
				"Publish the change; TikTok reviews the ad again."},
			Links: []Link{{Label: "Open TikTok Ads Manager", URL: tiktokAdsManager(a.ExternalID, "perf/campaign")}},
		})
	}
	for _, c := range steps {
		if o.settled(ctx, a, c.Key) || o.pending(ctx, a, c.Key) {
			continue
		}
		c.Kind, c.Status = KindTikTokStep, ChangeManual
		o.log(ctx, a, c)
	}
	return nil
}

// tikTokAct dismisses a TikTok step; nothing else can be done with one.
func (o *AutoOptimiser) tikTokAct(_ context.Context, _ *ent.ConnectedAccount, c Change, action string) (Change, error) {
	if action == "dismiss" && c.Status == ChangeManual {
		c.Status = ChangeDismissed
		return c, nil
	}
	return c, errNotNow
}
