package adsetup

import "strings"

// manualSteps are the numbered steps for a check MarketFlow cannot fix itself, by item key (the part
// before ":"). Provider menus as of 2026-11-25. An item's own steps win.
var manualSteps = map[string][]string{
	"google.account": {
		"Open Google Ads and pick this account at the top right.",
		"Go to Billing, then Payment methods, and add a card or another way to pay.",
		"Follow any red or yellow notice at the top of the page.",
		"Come back here and press Check again.",
	},
	"google.permission": {
		"Press Reconnect Google Ads.",
		"On the Google Ads card press Add or change accounts.",
		"On Google's screen leave every permission ticked and press Continue.",
		"Choose the same account, then come back here and press Check again.",
	},
	"google.manager": {
		"Open Google Ads and pick this account at the top right.",
		"Go to Admin, Access and security, then the Managers tab.",
		"Accept MarketFlow's request if one is waiting. If there is none, ask MarketFlow support to send it.",
	},
	"google.conversion_action": {
		"Open Goals, then Conversions, Summary in Google Ads.",
		"Open the conversion named here and press Edit settings.",
		"Under Goal and action optimization choose Primary, then save.",
	},
	"google.goals": {
		"Open each campaign named here in Google Ads and go to Settings, Goals.",
		"Add the goal named here and save.",
	},
	"google.status": {
		"Open the page and find the campaign or ad named here.",
		"Point at its status to read what Google asks for.",
		"Edit the ad, or press Appeal if you think Google is wrong.",
	},
	"google.customer_list": {
		"In Google Ads open Tools, Shared library, Audience manager, then Your data segments.",
		"Press plus, Customer list, and upload only people who agreed to their details being used for ads.",
	},
	"meta.account": {
		"Open the page and read the notice about this ad account.",
		"Pay what is owed, or press Request review.",
		"Come back here and press Check again.",
	},
	"meta.funding": {
		"Open Meta billing and pick this ad account.",
		"Under Payment methods press Add payment method.",
		"If you pay before ads run, also press Add funds.",
	},
	"meta.spend_cap": {
		"Open Meta billing and pick this ad account.",
		"Find Account spending limit and press Edit.",
		"Type the most this account may spend and save.",
	},
	"meta.pixel": {
		"Open Events Manager and pick the pixel named here.",
		"Press Set up, then Install the code on your website, and follow the steps.",
		"Open your website once, then press Check again here.",
	},
	"meta.conversions_api": {
		"Ask for both an email and a phone number on your forms.",
		"Keep sending leads for a few days, then press Check again.",
	},
	"meta.lead_form": {
		"Open the page with the Facebook login that manages your Page.",
		"Choose your Page and press Accept.",
		"Come back here and press Check again, then create the form.",
	},
	"meta.instagram": {
		"Open the page with the Facebook login that manages your Page.",
		"Press Connect account and sign in to your Instagram professional account.",
		"In MarketFlow open Connected accounts, connect Meta again and tick it.",
	},
	"meta.whatsapp": {
		"Open the page with the Facebook login that manages your Page.",
		"Type your business WhatsApp number and enter the code WhatsApp sends you.",
	},
	"meta.domain": {
		"Open Meta Business settings, Brand safety, Domains and press Add.",
		"Type your website's domain, without https:// or www.",
		"Choose the DNS option and copy the TXT record Meta shows.",
		"Add it where your domain is managed, wait a few minutes, then press Verify domain.",
	},
	"meta.policy": {
		"Open Ads Manager and find the ad named here.",
		"Read why Meta flagged it, then edit the ad or press Request review.",
	},
	"tiktok.account": {
		"Open TikTok Ads Manager with the button and pick this account at the top right.",
		"Read the notice at the top of the page and send TikTok the details it asks for.",
		"Come back here and press Check again.",
	},
	"tiktok.funding": {
		"Open the payment page with the button.",
		"Press Add balance to pay before your ads run, or add a card under Payment method.",
		"Come back here and press Check again.",
	},
	"tiktok.events": {
		"Nothing to do for your MarketFlow pages: the first lead from a TikTok ad switches the pixel on.",
		"Do you have a website of your own? Open Events Manager with the button, choose the pixel and follow Set up web events.",
	},
	"tiktok.lead_form": {
		"Open the instant forms with the button and press Create.",
		"Choose the lead form, ask for name, phone number and email, and add the link of your privacy policy.",
		"Press Publish, then come back here and press Check again.",
	},
	"tiktok.business_center": {
		"Open Business Center with the button and sign in with the TikTok login of this ad account.",
		"Press Create, name it after your business, then add this ad account under Assets, Advertiser accounts.",
	},
	"tiktok.policy": {
		"Open TikTok Ads Manager with the button, go to the Ad tab and find the ad named here.",
		"Move the mouse over Not delivering and press View more to read the reason.",
		"Is TikTok wrong? Press Appeal. Is it right? Change what it names in the Studio and run the ad again.",
	},
}

// handSteps are how to do an automatic fix on the platform itself, for the day the platform refuses
// MarketFlow (byHand), with the page they start on (config.go, DefaultLinks). The two fixes that only
// change MarketFlow's own settings have none.
var handSteps = map[string]struct {
	link, label string
	steps       []string
}{
	"google.conversion_action": {"google_goals", "Open conversions", []string{
		"Open the page and press New conversion action.",
		"Choose Import, then Track conversions from clicks, and press Continue.",
		"Name it \"Qualified lead (MarketFlow)\", choose the category Qualified lead, count One, and save.",
		"Come back here and press Check again.",
	}},
	"google.goals": {"google_campaigns", "Open campaigns", []string{
		"Open each campaign named here and go to Settings, Goals.",
		"Add the goal named here and save.",
		"Come back here and press Check again.",
	}},
	"google.auto_tagging": {"google_settings", "Open account settings", []string{
		"Open the page and go to Auto-tagging.",
		"Tick \"Tag the URL that people click through from my ad\" and save.",
		"Come back here and press Check again.",
	}},
	"google.call": {"google_assets", "Open assets", []string{
		"Open the page, press the plus button and choose Call.",
		"Choose your country, type your phone number and save.",
		"Come back here and press Check again.",
	}},
	"meta.pixel": {"meta_events", "Open Events Manager", []string{
		"Open Events Manager with the button and pick this ad account.",
		"Press Connect data, choose Web and press Connect.",
		"Name it after your business and press Create.",
		"Come back here and press Check again. MarketFlow then sends your leads to it.",
	}},
	"meta.lead_form": {"meta_forms", "Open lead forms", []string{
		"Open the page, choose your Page and press Create form.",
		"Ask for full name, phone number and email, and add the link of your privacy policy.",
		"Press Publish, then come back here and press Check again.",
	}},
	"tiktok.pixel": {"tiktok_events", "Open Events Manager", []string{
		"Open Events Manager with the button and press Connect data source.",
		"Choose Web, name the pixel after your business and press Create.",
		"Come back here and press Check again.",
	}},
}

// withSteps adds the manual steps to every item that is not done and has no fix or steps of its own.
func withSteps(items []Item) []Item {
	for i := range items {
		it := &items[i]
		if it.Status == StatusOK || it.Fix != nil || len(it.Steps) > 0 {
			continue
		}
		if it.Status == StatusInfo && it.Link == nil {
			continue
		}
		key, _, _ := strings.Cut(it.Key, ":")
		it.Steps = manualSteps[key]
	}
	return items
}
