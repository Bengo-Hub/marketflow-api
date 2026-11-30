// Package posttune fits a post's caption to the platform it goes to (owner, 2026-11-30: every
// post goes out platform-tuned). The words, contacts and per-platform link line are written
// elsewhere (creative.PostKit, postcaption); this adds the platform's own habits on top:
//
//   - hashtags: how many each platform rewards, read 2026-11-30. Instagram advises 3 to 5
//     (Instagram @creators, 2024; the limit is 30). TikTok caps a caption at 5 hashtags since
//     2025 and favours a few specific ones. YouTube shows the first 3 above the title and ignores
//     every hashtag on a video with more than 60. Facebook hashtags add little reach, so at most 2.
//   - YouTube's title is the caption's first line: hashtags are taken out of it (they belong in
//     the description) and it is cut to 100 characters there (publishing.youtubeTitle).
//
// Paid ads carry no hashtags: a hashtag in an ad is a link away from the ad's own button.
//
// Tune is idempotent: a tag already in the caption is not added again, so a retried post or a
// caption the owner already tagged comes out the same.
package posttune

import (
	"strings"
	"unicode"
)

// Spec is one platform's hashtag habit.
type Spec struct {
	// Hashtags is how many tags the caption ends with at most (0 for none added).
	Hashtags int
}

// Specs by platform (publishing.Platform*). A platform not listed gets nothing added.
var Specs = map[string]Spec{
	"instagram": {Hashtags: 5},
	"tiktok":    {Hashtags: 5},
	"youtube":   {Hashtags: 3},
	"facebook":  {Hashtags: 2},
}

// Tag cleans one hashtag: a leading #, letters, digits and underscores only, "" without a letter.
func Tag(s string) string {
	var b strings.Builder
	letter := false
	for _, c := range strings.TrimLeft(strings.TrimSpace(s), "#") {
		switch {
		case unicode.IsLetter(c):
			letter = true
			b.WriteRune(c)
		case unicode.IsDigit(c) || c == '_':
			b.WriteRune(c)
		}
	}
	if !letter || b.Len() > 40 {
		return ""
	}
	return "#" + b.String()
}

// FromWords makes a tag from a name ("Small Steps Cosmetics" to "#SmallStepsCosmetics").
func FromWords(s string) string {
	var b strings.Builder
	for _, w := range strings.Fields(s) {
		rs := []rune(w)
		rs[0] = unicode.ToUpper(rs[0])
		b.WriteString(string(rs))
	}
	return Tag(b.String())
}

// Tags cleans a list: valid tags, first spelling kept, no repeats (case-insensitive).
func Tags(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range in {
		t := Tag(s)
		if t == "" || seen[strings.ToLower(t)] {
			continue
		}
		seen[strings.ToLower(t)] = true
		out = append(out, t)
	}
	return out
}

// present lists the hashtags already in a caption, lower case.
func present(caption string) map[string]bool {
	out := map[string]bool{}
	for _, f := range strings.FieldsFunc(caption, func(r rune) bool { return unicode.IsSpace(r) || r == ',' }) {
		if strings.HasPrefix(f, "#") {
			if t := Tag(f); t != "" {
				out[strings.ToLower(t)] = true
			}
		}
	}
	return out
}

// Tune returns caption fitted to platform with tags (best first). The caption's own hashtags
// count towards the platform's number; on YouTube the first line (the title) loses its
// hashtags and they are kept in the description.
func Tune(platform, caption string, tags []string) string {
	platform = strings.ToLower(strings.TrimSpace(platform))
	caption = strings.TrimRight(caption, " \n")
	if platform == "youtube" {
		caption = youtubeFirstLine(caption)
	}
	spec, ok := Specs[platform]
	if !ok || spec.Hashtags == 0 || caption == "" {
		return caption
	}
	have := present(caption)
	room := spec.Hashtags - len(have)
	var add []string
	for _, t := range Tags(tags) {
		if room <= 0 {
			break
		}
		if have[strings.ToLower(t)] {
			continue
		}
		add = append(add, t)
		have[strings.ToLower(t)] = true
		room--
	}
	if len(add) == 0 {
		return caption
	}
	return caption + "\n\n" + strings.Join(add, " ")
}

// youtubeFirstLine moves the hashtags out of the first line (YouTube's title) to the end.
func youtubeFirstLine(caption string) string {
	first, rest, _ := strings.Cut(caption, "\n")
	var words, tags []string
	for _, w := range strings.Fields(first) {
		if strings.HasPrefix(w, "#") && Tag(w) != "" {
			tags = append(tags, Tag(w))
			continue
		}
		words = append(words, w)
	}
	if len(tags) == 0 || len(words) == 0 {
		return caption
	}
	out := strings.Join(words, " ")
	if rest != "" {
		out += "\n" + rest
	}
	return strings.TrimRight(out, " \n") + "\n\n" + strings.Join(tags, " ")
}
