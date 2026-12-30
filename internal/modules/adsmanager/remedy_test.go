package adsmanager

import (
	"strings"
	"testing"

	"github.com/bengobox/marketflow-api/internal/ent"
)

// Owner, 2026-12-30: "for each error provide a solution with link to the page and steps to do on the
// page". Every refusal gets steps and a page, the known ones their own.
func TestEveryFailedAdHasARemedy(t *testing.T) {
	const act = "act_145054189170160"
	for why, want := range map[string]struct{ code, url, page string }{
		needsOwner + "meta ad: 200 (code 31): This request requires the user to take a pending action: Tunadhani huenda mtu": {RemedyOwner,
			"https://adsmanager.facebook.com/adsmanager/manage/campaigns?act=145054189170160", ""},
		"gave up after 5 tries: meta ad: 200 (code 31): pending action": {RemedyOwner,
			"https://adsmanager.facebook.com/adsmanager/manage/campaigns?act=145054189170160", ""},
		needsWhatsApp + noNumber: {RemedyWhatsApp, WhatsAppLinkURL, ""},
		"Meta did not accept the lead form: You must accept the Lead Generation Terms of Service":            {RemedyLeadTerms, LeadTermsURL, ""},
		"the ad account is no longer connected; reconnect it":                                                {RemedyReconnect, "", integrationsPage},
		"gave up after 5 tries: meta adset: 400 (code 190): Error validating access token":                   {RemedyReconnect, "", integrationsPage},
		"Meta did not accept the campaign: Your ad account has been disabled":                                {RemedyRestricted, "https://www.facebook.com/accountquality/145054189170160", ""},
		"meta ad: 400 (code 100): The account spending limit was reached":                                    {RemedySpendLimit, BillingURL(act), ""},
		"meta ad: 400 (code 100): No payment method: update your payment method":                             {RemedyPayment, BillingURL(act), ""},
		"Meta did not accept the audience, budget or goal of this ad: Your budget is too low":                {RemedyBudget, "", ""},
		"meta campaign: 403 (code 200): Ad account owner has NOT granted ads_management":                     {RemedyPermission, "https://business.facebook.com/settings/pages", ""},
		"gave up after 5 tries: meta creative: 500 (code 2): An unexpected error has occurred. Please retry": {RemedyOther, "https://adsmanager.facebook.com/adsmanager/manage/campaigns?act=145054189170160", ""},
		videoGone: {RemedyVideoGone, "", "studio"},
	} {
		m := remedyFor(State{Stage: StageFailed, FailedAt: StageAd, Error: why}, act, "", true)
		if m.Code != want.code || m.Title == "" || m.Text == "" || len(m.Steps) == 0 {
			t.Errorf("%s: %+v", why, m)
			continue
		}
		if want.url+want.page == "" {
			continue
		}
		if len(m.Links) == 0 || m.Links[0].URL != want.url || m.Links[0].Page != want.page || m.Links[0].Label == "" {
			t.Errorf("%s: links %+v", why, m.Links)
		}
		if m.Code != RemedyOther && strings.Contains(m.Text+strings.Join(m.Steps, ""), "code 1") {
			t.Errorf("%s shows Meta's code to the owner: %+v", why, m)
		}
	}

	// A rejected ad opens the ad itself; it is not tried again as it is.
	m := remedyFor(State{Stage: StageFailed, FailedAt: StageReview, Review: "DISAPPROVED", Error: "Misleading claims"}, act, "52560544310896", false)
	if m.Code != RemedyRejected || !strings.HasSuffix(m.Links[0].URL, "selected_campaign_ids=52560544310896") || !strings.HasPrefix(m.Text, "Misleading claims.") {
		t.Errorf("a rejected ad: %+v", m)
	}

	// Facebook shows its button only while an ad is edited, so the link opens what Meta already made.
	m = remedyFor(State{Stage: StageFailed, FailedAt: StageAd, CampaignID: "11", AdSetID: "22", Error: needsOwner}, act, "11", true)
	if !strings.Contains(m.Links[0].URL, "/adsets/edit?act=145054189170160&selected_campaign_ids=11&selected_adset_ids=22") ||
		!strings.Contains(strings.Join(m.Steps, " "), "Start authentication") {
		t.Errorf("a locked account: %+v", m)
	}

	c := &ent.Campaign{Status: CampaignFailed, Metadata: map[string]any{"quote": Quote{AccountID: act},
		"launch": stored{State: State{Stage: StageFailed, FailedAt: StageAd, Error: needsOwner + "x"}}}}
	if m := RemedyOf(c); m == nil || !strings.Contains(m.Links[0].URL, "act=145054189170160") {
		t.Errorf("the ad account of the boost is not in the link: %+v", m)
	}
	c.Metadata["launch"] = stored{State: State{Stage: StageReview}}
	if m := RemedyOf(c); m != nil {
		t.Errorf("an ad in review needs no remedy: %+v", m)
	}
}
