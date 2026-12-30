package adlinks

import "testing"

func TestGoogleLinks(t *testing.T) {
	cases := map[string][2]string{
		"asset group": {GoogleAssetGroup("201-895-8413", "24538030746", "6777445941"),
			"https://ads.google.com/aw/assetgroup/edit?campaignId=24538030746&assetgroupId=6777445941&__e=2018958413"},
		"settings": {GoogleCampaignSettings("2018958413", "24538030746"),
			"https://ads.google.com/aw/campaigns/settings?campaignId=24538030746&__e=2018958413"},
		"groups": {GoogleAssetGroups("2018958413", "24538030746"),
			"https://ads.google.com/aw/assetgroups?campaignId=24538030746&__e=2018958413"},
		"no campaign": {GoogleConversions("2018958413"), "https://ads.google.com/aw/conversions?__e=2018958413"},
		"bad ids dropped": {Google("campaigns/settings", "x&y=1", "campaignId", "1;drop"),
			"https://ads.google.com/aw/campaigns/settings"},
		"meta": {MetaCampaign("act_123", "456"), "https://adsmanager.facebook.com/adsmanager/manage/campaigns?act=123&selected_campaign_ids=456"},
		"meta ad set to edit": {MetaEdit("act_123", "456", "789"),
			"https://adsmanager.facebook.com/adsmanager/manage/adsets/edit?act=123&selected_campaign_ids=456&selected_adset_ids=789"},
		"meta campaign to edit": {MetaEdit("act_123", "456", ""), "https://adsmanager.facebook.com/adsmanager/manage/campaigns/edit?act=123&selected_campaign_ids=456"},
		"meta nothing made yet": {MetaEdit("act_123", "", ""), "https://adsmanager.facebook.com/adsmanager/manage/campaigns?act=123"},
		"tiktok":                {TikTokCampaign("789", ""), "https://ads.tiktok.com/i18n/perf/campaign?aadvid=789"},
	}
	for name, c := range cases {
		if c[0] != c[1] {
			t.Errorf("%s: got %s, want %s", name, c[0], c[1])
		}
	}
}

func TestWithAccount(t *testing.T) {
	if got := WithAccount("https://ads.google.com/aw/conversions", "201-895-8413"); got != "https://ads.google.com/aw/conversions?__e=2018958413" {
		t.Fatal(got)
	}
	if got := WithAccount("https://ads.google.com/aw/campaigns?campaignId=1", "2018958413"); got != "https://ads.google.com/aw/campaigns?campaignId=1&__e=2018958413" {
		t.Fatal(got)
	}
	if got := WithAccount("https://ads.google.com/aw/x?__e=1", "2"); got != "https://ads.google.com/aw/x?__e=1" {
		t.Fatal(got)
	}
	if got := WithAccount("https://business.facebook.com/x", "2"); got != "https://business.facebook.com/x" {
		t.Fatal(got)
	}
}
