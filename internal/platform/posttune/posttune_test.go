package posttune

import (
	"strings"
	"testing"
)

func TestTunePerPlatform(t *testing.T) {
	tags := []string{"#GiftRegistry", "Nairobi", "#Kenya", "#Wedding", "#Zawadi", "#Harusi", "#2026"}
	cap := "Something is coming\nFollow us for clue 2"
	for platform, want := range map[string]int{"instagram": 5, "tiktok": 5, "youtube": 3, "facebook": 2, "whatsapp": 0} {
		got := Tune(platform, cap, tags)
		if n := len(present(got)); n != want {
			t.Errorf("%s: %d tags, want %d:\n%s", platform, n, want, got)
		}
		if !strings.HasPrefix(got, cap) {
			t.Errorf("%s: words changed: %q", platform, got)
		}
	}
}

func TestTuneIsIdempotentAndCountsOwnTags(t *testing.T) {
	once := Tune("instagram", "Soap #Handmade", []string{"#handmade", "#Nairobi", "#Soap", "#Skin", "#Gift", "#Extra"})
	if strings.Count(strings.ToLower(once), "#handmade") != 1 || len(present(once)) != 5 {
		t.Fatalf("%q", once)
	}
	if again := Tune("instagram", once, []string{"#Nairobi", "#New"}); again != once {
		t.Fatalf("not idempotent:\n%q\n%q", once, again)
	}
}

func TestTuneYouTubeTitle(t *testing.T) {
	got := Tune("youtube", "New gift baskets #Gifts #Nairobi\nOrder on WhatsApp", nil)
	if first := strings.SplitN(got, "\n", 2)[0]; first != "New gift baskets" {
		t.Fatalf("title %q in %q", first, got)
	}
	if !strings.HasSuffix(got, "#Gifts #Nairobi") {
		t.Fatalf("tags lost: %q", got)
	}
}

func TestTagHelpers(t *testing.T) {
	if FromWords("small steps cosmetics") != "#SmallStepsCosmetics" || Tag("#20") != "" || Tag(" #a b") != "#ab" {
		t.Fatal("tags")
	}
	if got := Tags([]string{"#A", "#a", "", "#B"}); len(got) != 2 {
		t.Fatalf("%v", got)
	}
}
