package creative

import (
	"context"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/platform/postcaption"
)

// The page of what an ad is about, for its caption on every platform
// (owner, 2026-12-08: the kids' coding ad's caption should carry the kids' courses page, not the home
// page; any business's matching product, service or category):
//  1. the page of the offering the brief advertises (the catalogue item picked for it);
//  2. else the catalogue item whose name clearly matches the brief's title.
// The caption carries it as its own line (Compose); where the ad sends people stays the lead
// page or form, so a sign-up ad keeps its sign-up.

// OfferingSearch finds catalogue items for a query (Offerings.Search).
type OfferingSearch func(ctx context.Context, tenantID uuid.UUID, q string, limit int) ([]Offering, error)

// OfferLine is the caption line with the tagged page of what the brief advertises ("More about it:
// <page>"), "" when there is no page. Compose and the autopilot's caption previews both use it,
// so every caption carries the same line.
func (k *PostKit) OfferLine(ctx context.Context, b *ent.CreativeBrief) string {
	if k == nil || b == nil {
		return ""
	}
	page := k.OfferingPage(ctx, b)
	if page == "" {
		return ""
	}
	if tagged := postcaption.Tag(page, b.ID.String(), "social", "social"); tagged != "" {
		return "More about it: " + tagged
	}
	return ""
}

// OfferingPage is the page of what the brief advertises, "" when there is none or no clear match.
func (k *PostKit) OfferingPage(ctx context.Context, b *ent.CreativeBrief) string {
	if b == nil {
		return ""
	}
	if u, _ := b.Offering["url"].(string); httpsPage(u) {
		return strings.TrimSpace(u)
	}
	if k.Search == nil || strings.TrimSpace(b.Title) == "" {
		return ""
	}
	key, now := offeringPageKey(b.TenantID, b.Title), time.Now()
	if page, ok := cachedOfferingPage(key, now); ok {
		return page
	}
	found, err := k.Search(ctx, b.TenantID, b.Title, 5)
	if err != nil {
		return ""
	}
	page := BestOfferingPage(b.Title, found)
	storeOfferingPage(key, page, now)
	return page
}

// BestOfferingPage is the page of the offering whose name shares the most words with the theme,
// when it shares at least two and no other ties it: a guess between equals is not made.
func BestOfferingPage(theme string, list []Offering) string {
	words := themeWords(theme)
	best, bestScore, tie := "", 0, false
	for _, o := range list {
		if !httpsPage(o.URL) {
			continue
		}
		score := 0
		for w := range themeWords(o.Name + " " + o.Description) {
			if words[w] {
				score++
			}
		}
		switch {
		case score > bestScore:
			best, bestScore, tie = strings.TrimSpace(o.URL), score, false
		case score == bestScore && score > 0:
			tie = true
		}
	}
	if bestScore < 2 || tie {
		return ""
	}
	return best
}

// themeWords are the meaningful lower-case words of s (three letters or more, no filler).
func themeWords(s string) map[string]bool {
	stop := map[string]bool{"the": true, "and": true, "for": true, "with": true, "your": true, "our": true, "you": true,
		"leads": true, "sale": true, "ads": true, "new": true, "dec": true, "nov": true}
	out := map[string]bool{}
	for _, w := range strings.FieldsFunc(strings.ToLower(s), func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9')
	}) {
		if len(w) >= 3 && !stop[w] {
			out[w] = true
		}
	}
	return out
}

func httpsPage(u string) bool { return strings.HasPrefix(strings.TrimSpace(u), "https://") }
