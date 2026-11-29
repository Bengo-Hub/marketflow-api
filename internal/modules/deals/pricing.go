package deals

import (
	"math"
	"strings"
	"unicode"
)

// A deal's amount is either linked or custom (owner, 2026-11-29). Linked: line items picked from
// what the tenant already prices (inventory, website services and courses, subscription plans,
// credit bundles), each with its catalogue price kept for reference, a unit price the user may
// change for the package, plan tier or negotiated rate, and a quantity; the deal value is their
// sum. Custom: uncosted work (software development, integrations) where the user types the amount.
// Either way the user can edit it on the deal. A deal with no amount yet is flagged as needing a
// quote, never shown as a silent zero. Everything lives in the deal's metadata, so no schema
// change is needed.

// Metadata keys of a deal's pricing.
const (
	MetaLineItems  = "line_items"
	MetaPricing    = "pricing"     // PricingLinked | PricingCustom
	MetaNeedsQuote = "needs_quote" // true when there is no amount yet
)

// Pricing modes.
const (
	PricingLinked = "linked"
	PricingCustom = "custom"
)

// maxLineItems keeps a deal's metadata small.
const maxLineItems = 50

// LineItem is one priced line of a deal.
type LineItem struct {
	Source   string `json:"source"`              // inventory | website | profile | brand | pos_promotion | plan | credit_bundle | manual
	SourceID string `json:"source_id,omitempty"` // the owner's id (item id, plan code, bundle code, website id)
	Kind     string `json:"kind,omitempty"`      // GOODS | SERVICE | COURSE | PRODUCT | PLAN | CREDIT_BUNDLE | PROMOTION
	Name     string `json:"name"`
	// Tier is the package, plan tier or billing cycle the price is for ("Growth, monthly").
	Tier     string  `json:"tier,omitempty"`
	Quantity float64 `json:"quantity"`
	// UnitPrice is the agreed price per unit in the deal's currency; nil while it is not costed.
	UnitPrice *float64 `json:"unit_price"`
	// CatalogPrice and CatalogCurrency are what the source asked when the line was linked.
	CatalogPrice    *float64 `json:"catalog_price,omitempty"`
	CatalogCurrency string   `json:"catalog_currency,omitempty"`
	Note            string   `json:"note,omitempty"`
}

// Amount is the line's total, or nil while it is not costed.
func (l LineItem) Amount() *float64 {
	if l.UnitPrice == nil {
		return nil
	}
	v := round2(*l.UnitPrice * l.Quantity)
	return &v
}

// ParseLineItems reads a deal's line items from metadata, dropping lines without a name and
// fixing a missing or negative quantity or price.
func ParseLineItems(meta map[string]any) []LineItem {
	raw, _ := meta[MetaLineItems].([]any)
	if raw == nil {
		if typed, ok := meta[MetaLineItems].([]LineItem); ok {
			for _, l := range typed {
				raw = append(raw, lineToMap(l))
			}
		}
	}
	out := make([]LineItem, 0, len(raw))
	for _, r := range raw {
		m, _ := r.(map[string]any)
		if m == nil {
			continue
		}
		l := LineItem{
			Source: str(m["source"]), SourceID: str(m["source_id"]), Kind: str(m["kind"]),
			Name: str(m["name"]), Tier: str(m["tier"]), Note: str(m["note"]),
			CatalogCurrency: strings.ToUpper(str(m["catalog_currency"])),
		}
		if l.Name == "" {
			continue
		}
		if l.Source == "" {
			l.Source = "manual"
		}
		l.Quantity = 1
		if q, ok := num(m["quantity"]); ok && q > 0 {
			l.Quantity = q
		}
		if p, ok := num(m["unit_price"]); ok && p >= 0 {
			v := round2(p)
			l.UnitPrice = &v
		}
		if p, ok := num(m["catalog_price"]); ok && p >= 0 {
			v := round2(p)
			l.CatalogPrice = &v
		}
		out = append(out, l)
		if len(out) == maxLineItems {
			break
		}
	}
	return out
}

// Priced is a deal's pricing after ApplyPricing.
type Priced struct {
	Metadata map[string]any
	Value    *float64
}

// ApplyPricing settles a deal's value and pricing metadata. With line items and no custom mode the
// value is their total (the client's value is ignored, so the board and the deal never disagree).
// In custom mode, or with no line items, the value is the one given. needs_quote is set when
// there is no amount, or a linked line is not costed yet. meta is not changed.
func ApplyPricing(meta map[string]any, value *float64) Priced {
	out := make(map[string]any, len(meta)+3)
	for k, v := range meta {
		out[k] = v
	}
	lines := ParseLineItems(meta)
	mode := str(meta[MetaPricing])
	if mode != PricingCustom {
		mode = PricingLinked
		if len(lines) == 0 {
			mode = PricingCustom
		}
	}
	if value != nil {
		v := round2(math.Max(*value, 0))
		value = &v
	}
	uncosted := false
	if mode == PricingLinked {
		total := 0.0
		for _, l := range lines {
			if a := l.Amount(); a != nil {
				total += *a
			} else {
				uncosted = true
			}
		}
		total = round2(total)
		value = &total
	}
	needsQuote := uncosted || value == nil || *value == 0
	items := make([]any, 0, len(lines))
	for _, l := range lines {
		items = append(items, lineToMap(l))
	}
	if len(lines) > 0 || meta[MetaLineItems] != nil {
		out[MetaLineItems] = items
	}
	out[MetaPricing] = mode
	out[MetaNeedsQuote] = needsQuote
	return Priced{Metadata: out, Value: value}
}

// touchesPricing reports whether an update changes the pricing.
func touchesPricing(meta map[string]any) bool {
	for _, k := range []string{MetaLineItems, MetaPricing} {
		if _, ok := meta[k]; ok {
			return true
		}
	}
	return false
}

// mergeMetadata applies patch over base: a key set to null is removed, the rest replaced.
func mergeMetadata(base, patch map[string]any) map[string]any {
	out := make(map[string]any, len(base)+len(patch))
	for k, v := range base {
		out[k] = v
	}
	for k, v := range patch {
		if v == nil {
			delete(out, k)
			continue
		}
		out[k] = v
	}
	return out
}

func lineToMap(l LineItem) map[string]any {
	m := map[string]any{"source": l.Source, "name": l.Name, "quantity": l.Quantity, "unit_price": nil}
	if l.UnitPrice != nil {
		m["unit_price"] = *l.UnitPrice
	}
	if a := l.Amount(); a != nil {
		m["amount"] = *a
	}
	for k, v := range map[string]string{"source_id": l.SourceID, "kind": l.Kind, "tier": l.Tier, "note": l.Note, "catalog_currency": l.CatalogCurrency} {
		if v != "" {
			m[k] = v
		}
	}
	if l.CatalogPrice != nil {
		m["catalog_price"] = *l.CatalogPrice
	}
	return m
}

// PriceOption is something the tenant already prices that a deal line can link to.
type PriceOption struct {
	Source      string `json:"source"`
	SourceID    string `json:"source_id"`
	Kind        string `json:"kind"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Tier        string `json:"tier,omitempty"`
	// Group is the plan's service or the credit bundle's service, for grouping in the picker.
	Group string `json:"group,omitempty"`
	// CatalogPrice is the source's price in CatalogCurrency; nil when the source has none (an
	// uncosted service is still linked, then quoted by hand).
	CatalogPrice    *float64 `json:"catalog_price"`
	CatalogCurrency string   `json:"catalog_currency"`
	// UnitPrice is CatalogPrice in the deal's currency; nil when there is no price or no rate.
	UnitPrice *float64 `json:"unit_price"`
	Currency  string   `json:"currency"`
}

// Line is the option as a deal line of quantity 1 at its converted price.
func (o PriceOption) Line() LineItem {
	l := LineItem{Source: o.Source, SourceID: o.SourceID, Kind: o.Kind, Name: o.Name, Tier: o.Tier, Quantity: 1,
		CatalogPrice: o.CatalogPrice, CatalogCurrency: o.CatalogCurrency}
	if o.UnitPrice != nil {
		v := round2(*o.UnitPrice)
		l.UnitPrice = &v
	}
	return l
}

// MatchOption picks the option a lead asked about: one whose source id equals a term ("software"
// from /contact?service=software), else one whose whole name is in a term or whose name holds the
// whole term, else one whose every significant word is in the terms. Priced options win ties; nil
// when nothing matches, so a deal is never priced from a guess.
func MatchOption(opts []PriceOption, terms ...string) *PriceOption {
	var norm []string
	for _, t := range terms {
		if n := normalize(t); n != "" {
			norm = append(norm, n)
		}
	}
	if len(norm) == 0 || len(opts) == 0 {
		return nil
	}
	pick := func(match func(o PriceOption) bool) *PriceOption {
		var best *PriceOption
		for i := range opts {
			if !match(opts[i]) {
				continue
			}
			if best == nil || (best.CatalogPrice == nil && opts[i].CatalogPrice != nil) {
				best = &opts[i]
			}
		}
		return best
	}
	if o := pick(func(o PriceOption) bool {
		id := normalize(o.SourceID)
		for _, t := range norm {
			if id != "" && id == t {
				return true
			}
		}
		return false
	}); o != nil {
		return o
	}
	if o := pick(func(o PriceOption) bool {
		name := normalize(o.Name)
		if len(name) < 3 {
			return false
		}
		for _, t := range norm {
			if strings.Contains(" "+t+" ", " "+name+" ") || (len(t) >= 4 && strings.Contains(" "+name+" ", " "+t+" ")) {
				return true
			}
		}
		return false
	}); o != nil {
		return o
	}
	all := " " + strings.Join(norm, " ") + " "
	return pick(func(o PriceOption) bool {
		words := significant(normalize(o.Name))
		if len(words) < 2 {
			return false
		}
		for _, w := range words {
			if !strings.Contains(all, " "+w+" ") {
				return false
			}
		}
		return true
	})
}

var stopWords = map[string]bool{"and": true, "the": true, "for": true, "of": true, "a": true, "an": true, "to": true, "in": true, "with": true}

func significant(s string) []string {
	var out []string
	for _, w := range strings.Fields(s) {
		if !stopWords[w] && len(w) > 1 {
			out = append(out, w)
		}
	}
	return out
}

// normalize lower-cases s and keeps letters and digits, one space between words; "&" is "and".
func normalize(s string) string {
	s = strings.ToLower(strings.ReplaceAll(s, "&", " and "))
	var b strings.Builder
	space := false
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
			space = false
		} else if !space {
			b.WriteRune(' ')
			space = true
		}
	}
	return strings.TrimSpace(b.String())
}

func round2(v float64) float64 { return math.Round(v*100) / 100 }

func str(v any) string {
	s, _ := v.(string)
	return strings.TrimSpace(s)
}

func num(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, !math.IsNaN(n) && !math.IsInf(n, 0)
	case float32:
		return float64(n), true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	}
	return 0, false
}
