package integrations

import "testing"

func TestProfileLinks(t *testing.T) {
	got := profileLinks([]account{
		{Type: AccountYouTubeChannel, ExternalID: "UC123", Metadata: map[string]any{"handle": "@duka"}},
		{Type: AccountYouTubeChannel, ExternalID: "UC999"}, // a second channel: the first wins
		{Type: AccountFacebookPage, ExternalID: "1055"},
		{Type: AccountInstagramBusiness, ExternalID: "1789", DisplayName: "duka.ke"},
		{Type: AccountTikTokCreator, ExternalID: "open-1", DisplayName: "Duka"}, // no username
		{Type: AccountMetaAdAccount, ExternalID: "act_1"},
	})
	want := map[string]string{
		"youtube":   "https://www.youtube.com/@duka",
		"facebook":  "https://www.facebook.com/1055",
		"instagram": "https://www.instagram.com/duka.ke",
	}
	if len(got) != len(want) {
		t.Fatalf("got %v", got)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %q, want %q", k, got[k], v)
		}
	}

	if _, link, _ := profileLink(AccountYouTubeChannel, "UC123", "", map[string]any{"handle": "oldname"}); link != "https://www.youtube.com/channel/UC123" {
		t.Errorf("a handle without @ falls back to the channel id: %q", link)
	}
	if k, link, ok := profileLink(AccountTikTokCreator, "open-1", "", map[string]any{metaUsername: "@duka"}); !ok || k != "tiktok" || link != "https://www.tiktok.com/@duka" {
		t.Errorf("tiktok: %q %q %v", k, link, ok)
	}
}
