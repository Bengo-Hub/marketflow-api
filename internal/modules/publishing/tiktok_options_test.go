package publishing

import (
	"strings"
	"testing"
)

func TestTikTokPostInfoUsesTheChoice(t *testing.T) {
	ci := tiktokCreator{PrivacyLevelOptions: []string{"PUBLIC_TO_EVERYONE", "SELF_ONLY"}}
	p := Post{Caption: "Hi", AIGenerated: true, TikTok: &TikTokOptions{PrivacyLevel: "PUBLIC_TO_EVERYONE", AllowComment: true, BrandOrganic: true}}
	info, err := tiktokPostInfo(ci, p, "SELF_ONLY")
	if err != nil {
		t.Fatal(err)
	}
	if info["privacy_level"] != "PUBLIC_TO_EVERYONE" || info["disable_comment"] != false || info["disable_duet"] != true ||
		info["disable_stitch"] != true || info["is_aigc"] != true || info["brand_organic_toggle"] != true {
		t.Fatalf("post_info %v", info)
	}
	if _, ok := info["brand_content_toggle"]; ok {
		t.Fatal("brand_content_toggle sent although not chosen")
	}
}

func TestTikTokPostInfoCreatorSettingsWin(t *testing.T) {
	ci := tiktokCreator{PrivacyLevelOptions: []string{"SELF_ONLY"}, CommentDisabled: true}
	p := Post{TikTok: &TikTokOptions{PrivacyLevel: "SELF_ONLY", AllowComment: true, AllowDuet: true, AllowStitch: true}}
	info, err := tiktokPostInfo(ci, p, "")
	if err != nil {
		t.Fatal(err)
	}
	if info["disable_comment"] != true || info["disable_duet"] != false {
		t.Fatalf("a creator who turned comments off keeps them off: %v", info)
	}
	p.TikTok.PrivacyLevel = "PUBLIC_TO_EVERYONE"
	if _, err := tiktokPostInfo(ci, p, ""); err == nil {
		t.Fatal("a privacy level the creator may not use must fail")
	}
}

func TestTikTokPostInfoWithoutChoiceKeepsDefaults(t *testing.T) {
	ci := tiktokCreator{PrivacyLevelOptions: []string{"SELF_ONLY"}, StitchDisabled: true}
	info, err := tiktokPostInfo(ci, Post{}, "SELF_ONLY")
	if err != nil {
		t.Fatal(err)
	}
	if info["privacy_level"] != "SELF_ONLY" || info["disable_comment"] != false || info["disable_stitch"] != true {
		t.Fatalf("defaults %v", info)
	}
}

// An autopilot post set to everyone on a private account goes to the widest audience the account
// allows, never wider than the setting and never down to Only me; a person's own choice is never
// changed.
func TestTikTokPostInfoAutopilotNarrowsToAllowed(t *testing.T) {
	private := tiktokCreator{PrivacyLevelOptions: []string{"FOLLOWER_OF_CREATOR", "MUTUAL_FOLLOW_FRIENDS", "SELF_ONLY"}}
	cases := []struct {
		ci       tiktokCreator
		fallback string
		want     string
	}{
		{private, "PUBLIC_TO_EVERYONE", "FOLLOWER_OF_CREATOR"},
		{tiktokCreator{PrivacyLevelOptions: []string{"MUTUAL_FOLLOW_FRIENDS", "SELF_ONLY"}}, "PUBLIC_TO_EVERYONE", "MUTUAL_FOLLOW_FRIENDS"},
		// Never wider than the setting, even when the account allows more.
		{tiktokCreator{PrivacyLevelOptions: []string{"PUBLIC_TO_EVERYONE", "FOLLOWER_OF_CREATOR", "SELF_ONLY"}}, "FOLLOWER_OF_CREATOR", "FOLLOWER_OF_CREATOR"},
		{tiktokCreator{PrivacyLevelOptions: []string{"SELF_ONLY"}}, "SELF_ONLY", "SELF_ONLY"},
	}
	for _, c := range cases {
		info, err := tiktokPostInfo(c.ci, Post{}, c.fallback)
		if err != nil || info["privacy_level"] != c.want {
			t.Errorf("%v from %s: got %v (%v), want %s", c.ci.PrivacyLevelOptions, c.fallback, info["privacy_level"], err, c.want)
		}
	}
	// A post meant for an audience is refused rather than sent where nobody sees it.
	for _, c := range []struct {
		ci       tiktokCreator
		fallback string
	}{
		{tiktokCreator{PrivacyLevelOptions: []string{"SELF_ONLY"}}, "PUBLIC_TO_EVERYONE"},
		{tiktokCreator{PrivacyLevelOptions: []string{"PUBLIC_TO_EVERYONE", "SELF_ONLY"}}, "MUTUAL_FOLLOW_FRIENDS"},
		{tiktokCreator{}, "PUBLIC_TO_EVERYONE"},
	} {
		if _, err := tiktokPostInfo(c.ci, Post{}, c.fallback); err == nil {
			t.Errorf("%v from %s must fail", c.ci.PrivacyLevelOptions, c.fallback)
		}
	}
	// The person's own choice is not narrowed: the post is refused instead.
	if _, err := tiktokPostInfo(private, Post{TikTok: &TikTokOptions{PrivacyLevel: "PUBLIC_TO_EVERYONE"}}, ""); err == nil {
		t.Error("a chosen level the account does not allow must fail")
	}
}

func TestTikTokBrandedContentNotPrivate(t *testing.T) {
	ci := tiktokCreator{PrivacyLevelOptions: []string{"SELF_ONLY"}}
	if _, err := tiktokPostInfo(ci, Post{TikTok: &TikTokOptions{PrivacyLevel: "SELF_ONLY", BrandContent: true}}, ""); err == nil {
		t.Fatal("branded content with SELF_ONLY must fail")
	}
}

func TestCheckTikTokChoice(t *testing.T) {
	cases := []struct {
		name    string
		o       *TikTokOptions
		consent bool
		want    string
	}{
		{"no options", nil, true, "choose who can see"},
		{"empty privacy", &TikTokOptions{}, true, "choose who can see"},
		{"unknown privacy", &TikTokOptions{PrivacyLevel: "FRIENDS"}, true, "unknown TikTok privacy"},
		{"branded private", &TikTokOptions{PrivacyLevel: "SELF_ONLY", BrandContent: true}, true, "branded content cannot be private"},
		{"no consent", &TikTokOptions{PrivacyLevel: "SELF_ONLY"}, false, "Music Usage Confirmation"},
		{"complete", &TikTokOptions{PrivacyLevel: "FOLLOWER_OF_CREATOR"}, true, ""},
	}
	for _, c := range cases {
		got := checkTikTokChoice(c.o, c.consent)
		if (c.want == "" && got != "") || (c.want != "" && !strings.Contains(got, c.want)) {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}
