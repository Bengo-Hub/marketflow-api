package publishing

import (
	"unicode/utf16"
	"unicode/utf8"
)

// Cross-posting, first step (growth plan Phase 7, owner 2026-12-08): the post plan shows, for
// each channel an approved post goes to, the rendition that channel gets and the caption's length
// against the channel's limit. The rendition is made once and linked to the original (a 9:16 copy
// is a rendition asset of the same version, reframe.go; an Instagram picture is fitted on the
// way), never a re-upload of a copy. The schedule is the existing one (BuildPostPlan).

// Renditions.
const (
	RenditionOriginal = "original"
	RenditionVertical = "vertical_copy" // the 9:16 copy of a landscape or square video
	RenditionFitted   = "fitted"        // a picture laid whole on Instagram's frame
)

// PostRendition is what one channel gets.
type PostRendition struct {
	Kind   string `json:"kind"`
	Width  int    `json:"width,omitempty"`
	Height int    `json:"height,omitempty"`
}

// renditionFor is the channel's rendition of the video or picture.
func renditionFor(platform string, v Video, media string, canReframe, canFit bool) PostRendition {
	posted := postedAs(platform, v, media, canReframe, canFit)
	r := PostRendition{Kind: RenditionOriginal, Width: posted.Width, Height: posted.Height}
	switch {
	case media == MediaPhoto && posted.URL != v.URL:
		r.Kind = RenditionFitted
	case posted.Width != v.Width || posted.Height != v.Height:
		r.Kind = RenditionVertical
	}
	return r
}

// captionLength is the caption's length as the channel counts it (TikTok in UTF-16 units) and the
// channel's limit (0 when it documents none). Hashtags each platform adds on posting are not in it.
func captionLength(platform, caption string) (n, limit int) {
	sp := specs[platform]
	if sp.captionUTF16 {
		return len(utf16.Encode([]rune(caption))), sp.MaxCaption
	}
	return utf8.RuneCountInString(caption), sp.MaxCaption
}
