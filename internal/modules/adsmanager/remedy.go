package adsmanager

import (
	"encoding/json"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/platform/adlinks"
)

// Remedy is what gets a failed ad running when only a person can: the cause in plain words, the steps
// in order and a button to the exact page they are done on (owner, 2026-12-30: "for each error provide
// a solution with link to the page and steps to do on the page", after two businesses saw Facebook's
// raw refusal). The campaign page and the Boost window show the same one.
type Remedy struct {
	Code  string   `json:"code"`
	Title string   `json:"title"`
	Text  string   `json:"text"`
	Steps []string `json:"steps,omitempty"`
	// Links open the pages of the steps, the one to start with first.
	Links []RemedyLink `json:"links,omitempty"`
	// Said is the platform's own answer behind it, nil when MarketFlow found the cause itself.
	Said *Said `json:"said,omitempty"`
}

// RemedyLink is a page the owner opens. Page is one of MarketFlow's own, under the business's slug.
// Step is the number of the step it belongs to, whose button it then is; 0 stands below all steps.
type RemedyLink struct {
	Label string `json:"label"`
	URL   string `json:"url,omitempty"`
	Page  string `json:"page,omitempty"`
	Step  int    `json:"step,omitempty"`
}

// Remedy codes.
const (
	RemedyOwner      = "FACEBOOK_NEEDS_YOU"
	RemedyLifted     = "FACEBOOK_LETS_YOU_AGAIN"
	RemedyWhatsApp   = "PAGE_WITHOUT_WHATSAPP"
	RemedyLeadTerms  = "LEAD_TERMS_NOT_ACCEPTED"
	RemedyReconnect  = "META_CONNECTION_ENDED"
	RemedyPermission = "META_PERMISSION_MISSING"
	RemedyRestricted = "AD_ACCOUNT_RESTRICTED"
	RemedySpendLimit = "ACCOUNT_SPENDING_LIMIT"
	RemedyPayment    = "PAYMENT_METHOD_NEEDED"
	RemedyRejected   = "AD_REJECTED"
	RemedyBudget     = "BUDGET_TOO_SMALL"
	RemedyVideoGone  = "VIDEO_DELETED"
	RemedyOther      = "LAUNCH_FAILED"
)

const (
	// integrationsPage is where a business connects its accounts again.
	integrationsPage = "settings/integrations"
	// AdsSetupPage lists what each ad account needs, with its spending limit.
	AdsSetupPage = "settings/ads-setup"
)

// RaiseLimitSteps raise an ad account's own spending limit: in MarketFlow (adsetup, "meta.spend_cap")
// or on Meta. A prepaid account has none (AccountMoney). Meta takes about 15 minutes for a change
// (https://www.facebook.com/business/help/1892523930869907, read 2027-01-02).
var RaiseLimitSteps = []string{
	"Open Ads setup, choose Meta and this ad account, find \"Account spending limit\" and press \"Raise the limit\".",
	"Or do it on Meta: open billing, choose this ad account, find \"Account spending limit\" and press Edit.",
}

// RaiseLimitLinks are the buttons of RaiseLimitSteps.
func RaiseLimitLinks(act string) []RemedyLink {
	return []RemedyLink{
		{Label: "Raise the limit", Page: AdsSetupPage, Step: 1},
		{Label: "Open Meta billing", URL: BillingURL(act), Step: 2},
	}
}

// Meta's words for a refusal, where its code alone does not tell what to do.
var (
	leadTermsWords  = regexp.MustCompile(`(?i)\blead ?(gen|ads?|generation)\b.{0,40}\b(terms|tos)\b|leadgen/tos`)
	restrictedWords = regexp.MustCompile(`(?i)\b(ad )?account\b.{0,40}\b(disabled|restricted|closed)\b|\(code 368\)`)
	limitWords      = regexp.MustCompile(`(?i)\bspend(ing)? (limit|cap)\b`)
	paymentWords    = regexp.MustCompile(`(?i)\bpayment method\b|\bunsettled\b|\bpast due\b|\bbilling info`)
	budgetWords     = regexp.MustCompile(`(?i)\bbudget\b.{0,60}\b(too (low|small)|at least|minimum)\b`)
	reconnectWords  = regexp.MustCompile(`(?i)\(code 190\)|\breconnect\b|\bconnect(ed|ing)? (it |meta )?again\b`)
	permissionWords = regexp.MustCompile(`(?i)\(code (10|200|294)\)|\bnot granted?\b.{0,40}\bpermission`)
)

// accountQuality lists what Meta holds against an ad account and takes a request for a review.
func accountQuality(act string) string {
	return "https://www.facebook.com/accountquality/" + url.PathEscape(strings.TrimPrefix(act, "act_"))
}

// authenticationVideo shows Facebook's check being done in Ads Manager, with the same message and
// number (Kyrios Systems, 2 minutes, looked at on 2027-01-01; the button comes at 0:38).
const authenticationVideo = "https://www.youtube.com/watch?v=xZ8rcWJcrjE"

// Pages of a person's own Facebook login. Facebook answers 404 for an Accounts Center page that does not
// exist, and these two asked for a sign-in (2027-01-01).
const (
	facebookLanguageURL  = "https://www.facebook.com/settings/?tab=language"
	facebookEmailURL     = "https://accountscenter.facebook.com/personal_info/contact_points"
	facebookTwoFactorURL = "https://accountscenter.facebook.com/password_and_security/two_factor"
)

// OwnerRemedy clears Facebook's hold on an ad account's new ads (error 31, subcode 3858385). watched
// says that the daily look (adsetup lookAtLock) runs for it, which needs the parts of a boost that is
// already there. Meta has no page about the hold: what clears it was read on 2026-12-30 and 2027-01-01
// from other ad tools (adkit.so, apogee.ad, adwhispr.com, larven.ai, pipeboard.co, hermoso.ai) and seen
// in authenticationVideo. It is on the person whose login made the call, not on the goal: Meta takes the
// campaign and the ad set and refuses the ad.
//
// Facebook shows its button on an ad only, and a refused boost has none. On 2027-01-01 an owner whom
// the steps sent to the ad set searched there for nothing, so a draft ad is made. Traffic, because on
// 2026-12-31 drafts with the goal Sales asked for a conversion event and that was taken for the cause.
// The same day that owner did these steps, and Facebook took the next ad after two days of refusals.
// The steps name the page "Verifications and ad transparency" because two owners had done that check
// (who pays for an ad) and took it for this one, and English because Facebook in Swahili, translated
// back by the browser, showed buttons that are not called what the steps say.
func OwnerRemedy(act string, watched bool) *Remedy {
	text := "It is not about the goal or the words of your ad. Facebook often does this when a login is new to a tool, and until it is done it refuses every new ad from it. Ads that already run keep running."
	if watched {
		text += " MarketFlow asks Facebook once a day for up to a week whether it is over, and writes to you when it is."
	}
	return &Remedy{Code: RemedyOwner, Title: "Facebook wants the person who connected Meta to confirm it is them", Text: text,
		Steps: []string{
			"On a computer, sign in to Facebook as the person who connected Meta to MarketFlow, in a private window. Set Facebook's language to English, and turn off page translation, any VPN and browser add-ons: they hide or rename Facebook's buttons.",
			"Open Ads Manager. Press Create, choose Traffic and press Continue. If it asks, choose Manual traffic campaign. This is only a draft: fill in nothing, publish nothing, and it costs nothing.",
			"In the list on the left click the third line, New Traffic Ad. Facebook shows its button only on an ad, not on a campaign and not on an ad set.",
			"On the right stands a red box, Review 1 error or Verifying your changes. Press Start authentication in it, choose your email, press Send email and paste the code. No email to choose? Add one to this Facebook login first, under Contact info.",
			"Close the draft and press Discard drafts. Then open the ad that failed in MarketFlow and press Try again. Do not boost the video a second time: Facebook refuses that one too. Your ad still gets its full number of days.",
			"No red box? Look for Start authentication in Meta billing too. Not there either: turn on two-factor authentication for this Facebook login, leave the ad alone for two days, then press Try again. The check often ends by itself after 2 to 5 days.",
			"The page Verifications and ad transparency, with Verify yourself or an organization, is another check: who stands behind an ad and who pays for it. Being verified there does not end this one.",
			"Refused again after the code? Connect Meta again with the same Facebook login, then press Try again.",
		},
		Links: []RemedyLink{
			{Label: "Open Ads Manager", URL: adlinks.MetaCampaign(act, ""), Step: 2},
			{Label: "Set the language", URL: facebookLanguageURL, Step: 1},
			{Label: "Watch it done (2 minutes)", URL: authenticationVideo, Step: 3},
			{Label: "Add an email", URL: facebookEmailURL, Step: 4},
			{Label: "Open Meta billing", URL: BillingURL(act), Step: 6},
			{Label: "Turn on two-factor", URL: facebookTwoFactorURL, Step: 6},
			{Label: "Connect Meta again", Page: integrationsPage, Step: 8},
		}}
}

// holdLifted stands in place of Facebook's refusal once Facebook passed a test ad on the account
// (HoldLifted).
const holdLifted = "Facebook lets this ad account make ads again. Press Try again and MarketFlow finishes this ad."

// liftedRemedy is the one step left then. MarketFlow does not take it by itself: the owner may have
// made the same ad by hand in the meantime, and would pay for both.
func liftedRemedy(act, campaign string) *Remedy {
	return &Remedy{Code: RemedyLifted, Title: "Facebook lets you make ads again. One press is left",
		Text: "MarketFlow asked Facebook with a test that makes no ad, and it passed. Nothing was spent.",
		Steps: []string{
			"Press Try again. MarketFlow carries on from where it stopped, and your ad gets its full number of days.",
			"Did you make the same ad by hand in Ads Manager meanwhile? Then leave this one, so you do not pay for both.",
		},
		Links: []RemedyLink{{Label: "Open Ads Manager", URL: adlinks.MetaCampaign(act, campaign)}}}
}

// heldByFacebook reports a launch that stopped on Facebook's hold.
func heldByFacebook(why string) bool {
	return strings.HasPrefix(why, needsOwner) || strings.Contains(why, "(code 31)")
}

// remedyFor reads why a launch failed. act is the ad account ("" when unknown: the links then open
// Meta's page without choosing the account), metaCampaign the campaign Meta made for it.
func remedyFor(st State, act, metaCampaign string, canRetry bool) *Remedy {
	m := explain(st, act, metaCampaign, canRetry)
	if m.Code != RemedyLifted { // that refusal is over
		if m.Said = st.Said; m.Said == nil {
			m.Said = saidIn(st.Error)
		}
	}
	return m
}

// explain is remedyFor without Meta's own words.
func explain(st State, act, metaCampaign string, canRetry bool) *Remedy {
	const (
		again    = "Come back here and press Try again: MarketFlow carries on from where it stopped."
		noCharge = " Nothing was spent."
		openAds  = "Open Ads Manager"
		openBill = "Open Meta billing"
	)
	why := st.Error
	ads := RemedyLink{Label: openAds, URL: adlinks.MetaCampaign(act, "")}
	quality := RemedyLink{Label: "Open Account Quality", URL: accountQuality(act)}
	billing := RemedyLink{Label: openBill, URL: BillingURL(act)}
	integrations := RemedyLink{Label: "Connect Meta again", Page: integrationsPage}
	switch {
	case why == holdLifted:
		return liftedRemedy(act, st.CampaignID)
	case heldByFacebook(why):
		return OwnerRemedy(act, st.AdSetID != "")
	case whatsAppMissing(why):
		return &Remedy{Code: RemedyWhatsApp, Title: "Your Facebook Page has no WhatsApp number linked",
			Text: "This ad opens WhatsApp, and Meta refuses that until a number is linked to the Page." + noCharge,
			Steps: []string{
				"Open the page with the button below, signed in with the Facebook login that manages your Page. When Facebook asks, switch to the Page.",
				"Type your business WhatsApp number and enter the code WhatsApp sends you.",
				again,
				"No WhatsApp number for the Page? Press Change goal and choose Website visits: the ad then opens your page and needs no link.",
			}, Links: []RemedyLink{{Label: "Link WhatsApp", URL: WhatsAppLinkURL}}}
	case leadTermsWords.MatchString(why):
		return &Remedy{Code: RemedyLeadTerms, Title: "Meta's lead ads terms are not accepted for your Page",
			Text: "An ad with a form runs only after the owner of the Page accepts them." + noCharge,
			Steps: []string{
				"Open the terms with the button below, signed in with the Facebook login that manages your Page.",
				"Choose the Page this ad runs as in the list (the terms count for one Page at a time), then press Accept.",
				again,
			}, Links: []RemedyLink{{Label: "Accept the terms", URL: LeadTermsURL}}}
	case strings.Contains(why, videoGone):
		return &Remedy{Code: RemedyVideoGone, Title: "The video of this ad was deleted", Text: "MarketFlow has nothing left to show." + noCharge,
			Steps: []string{"Open the Studio with the button below, choose another video and press Boost."},
			Links: []RemedyLink{{Label: "Open the Studio", Page: "studio"}}}
	case reconnectWords.MatchString(why):
		return &Remedy{Code: RemedyReconnect, Title: "The connection to Meta has ended",
			Text: "Facebook ends a connection after a password change or some months." + noCharge,
			Steps: []string{
				"Open Connected accounts with the button below and press Connect on Meta.",
				"On Facebook's screen leave every permission ticked and choose the same Page and ad account.",
				again,
			}, Links: []RemedyLink{integrations}}
	case restrictedWords.MatchString(why):
		return &Remedy{Code: RemedyRestricted, Title: "Meta has restricted this ad account",
			Text: "No ad of this account runs until Meta lifts it." + noCharge,
			Steps: []string{
				"Open Account Quality with the button below and choose this ad account.",
				"Read what Meta names. Confirm your identity or press Request review.",
				again,
			}, Links: []RemedyLink{quality, ads}}
	case limitWords.MatchString(why):
		return &Remedy{Code: RemedySpendLimit, Title: "The ad account's own spending limit is used up",
			Text:  "Meta stops every ad once the account has spent that much." + noCharge,
			Steps: append(slices.Clone(RaiseLimitSteps), "Do you load money before your ads run? Then there is no limit to raise: the money is used up. Open billing and press Add funds.", again),
			Links: RaiseLimitLinks(act)}
	case paymentWords.MatchString(why):
		return &Remedy{Code: RemedyPayment, Title: "Meta needs a way to pay for this ad account",
			Text: "Ads start once a card is there, or money is added." + noCharge,
			Steps: []string{
				"Open Meta billing with the button below and choose this ad account.",
				"Press Add payment method, or Add funds to pay before the ad runs. Pay what is still owed.",
				again,
			}, Links: []RemedyLink{billing}}
	case st.FailedAt == StageReview && (st.Review == "DISAPPROVED" || st.Review == "WITH_ISSUES"):
		return &Remedy{Code: RemedyRejected, Title: "Meta did not approve this ad", Text: strings.TrimSpace(clipWords(why, 300) + noCharge),
			Steps: []string{
				"Open the ad with the button below and read Meta's reason on it.",
				"Is Meta wrong? Open Account Quality with the second button, choose the ad and press Request review.",
				"Is it the text? Press Change text in MarketFlow, write it again without what Meta names, then press Try again.",
				"Is it the video or the picture? Change it in the Studio and boost the new version.",
			}, Links: []RemedyLink{{Label: "Open the ad", URL: adlinks.MetaCampaign(act, metaCampaign)}, quality}}
	case budgetWords.MatchString(why):
		return &Remedy{Code: RemedyBudget, Title: "The budget is too small for Meta", Text: clipWords(why, 300) + noCharge,
			Steps: []string{"Boost it again from the Studio with a higher budget or fewer days."}}
	case permissionWords.MatchString(why):
		return &Remedy{Code: RemedyPermission, Title: "Meta did not allow MarketFlow to do this",
			Text: "The Facebook login that connected Meta may not advertise with this Page or ad account." + noCharge,
			Steps: []string{
				"In Meta Business settings give that person Ads on the Page and Manage campaigns on the ad account.",
				"Open Connected accounts with the second button, connect Meta again and leave every permission ticked.",
				again,
			}, Links: []RemedyLink{{Label: "Open Business settings", URL: "https://business.facebook.com/settings/pages"}, integrations}}
	}
	out := &Remedy{Code: RemedyOther, Title: "Meta did not finish this ad"}
	if why != "" {
		out.Text = clipWords(why, 400)
	}
	out.Text = strings.TrimSpace(out.Text + noCharge)
	if canRetry {
		out.Steps = []string{"Press Try again: MarketFlow carries on from where it stopped.",
			"Same answer again? Open the ad account with the button below and do what its message asks, then press Try again."}
	} else {
		out.Steps = []string{"Open the ad account with the button below and look for a message from Meta.", "Then start a new boost from the Studio."}
	}
	out.Links = []RemedyLink{ads}
	return out
}

// clipWords shortens Meta's text and closes it with a full stop.
func clipWords(s string, n int) string {
	if r := []rune(strings.TrimSpace(s)); len(r) > n {
		s = string(r[:n]) + "..."
		return s
	}
	if s = strings.TrimRight(strings.TrimSpace(s), ". "); s == "" {
		return ""
	}
	return s + "."
}

// RemedyOf is what to do about a campaign whose launch failed, nil for any other.
func RemedyOf(c *ent.Campaign) *Remedy {
	return remedyAt(c, launchOf(c).State)
}

// remedyAt is RemedyOf for a launch state that is newer than the campaign's own record.
func remedyAt(c *ent.Campaign, st State) *Remedy {
	if st.Stage != StageFailed {
		return nil
	}
	var q Quote
	if b, err := json.Marshal(c.Metadata["quote"]); err == nil {
		_ = json.Unmarshal(b, &q)
	}
	return remedyFor(st, q.AccountID, st.CampaignID, retryable(CampaignFailed, st) == nil)
}
