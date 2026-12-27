package shareddefaults

import (
	"encoding/json"
	"strings"

	"github.com/bengobox/marketflow-api/internal/ent"
	flpseed "github.com/bengobox/marketflow-api/internal/flp/seed"
)

// KeyForeverBrand is the platform row (tenant_id NULL) that overrides the shared Forever brand
// brief: a JSON object with any of positioning, audience, offers, proof, objections, voice,
// voice_examples, competitors ([{"name","domain"}]) and market_research. A field the row leaves
// out or leaves empty keeps the code default from flp/seed/brand_context.json.
const KeyForeverBrand = "shared.forever_brand_context"

// Brand brief bounds, the same as the marketing OS brand context limits.
const (
	brandTextLen  = 1200
	brandItemLen  = 300
	brandListLen  = 20
	brandMaxComps = 10
)

// Competitor is one shared competitor with its website.
type Competitor struct {
	Name   string `json:"name"`
	Domain string `json:"domain"`
}

// ForeverBrandDefault is the brand brief every Forever tenant inherits field by field (owner,
// 2026-12-02): the whole umbrella brand shares it, and a tenant keeps only what it changes.
type ForeverBrandDefault struct {
	Positioning    string       `json:"positioning"`
	Audience       []string     `json:"audience"`
	Offers         []string     `json:"offers"`
	Proof          []string     `json:"proof"`
	Objections     []string     `json:"objections"`
	Voice          string       `json:"voice"`
	VoiceExamples  []string     `json:"voice_examples"`
	Competitors    []Competitor `json:"competitors"`
	MarketResearch string       `json:"market_research"`
	// Complaints are what customers in this market say goes wrong, in their words, from the
	// market research; a tenant's own list replaces them.
	Complaints []string `json:"complaints"`
}

// BrandTextFields and BrandListFields are the brand context fields the brief fills.
var (
	BrandTextFields = []string{"positioning", "voice"}
	BrandListFields = []string{"audience", "offers", "proof", "objections", "voice_examples"}
)

// codeBrand is the brief as shipped, read from the embedded seed file.
func codeBrand() ForeverBrandDefault {
	var b ForeverBrandDefault
	raw, err := flpseed.SeedFS.ReadFile("brand_context.json")
	if err == nil {
		_ = json.Unmarshal(raw, &b)
	}
	return b.bounded()
}

// overlayBrand lays a platform row over the code brief; an empty or unreadable field keeps the
// code value, so a bad row never empties the brief.
func overlayBrand(base ForeverBrandDefault, row string) ForeverBrandDefault {
	if strings.TrimSpace(row) == "" {
		return base
	}
	var over ForeverBrandDefault
	if json.Unmarshal([]byte(row), &over) != nil {
		return base
	}
	over = over.bounded()
	if over.Positioning != "" {
		base.Positioning = over.Positioning
	}
	if over.Voice != "" {
		base.Voice = over.Voice
	}
	if over.MarketResearch != "" {
		base.MarketResearch = over.MarketResearch
	}
	for _, p := range []struct{ dst, src *[]string }{
		{&base.Audience, &over.Audience}, {&base.Offers, &over.Offers}, {&base.Proof, &over.Proof},
		{&base.Objections, &over.Objections}, {&base.VoiceExamples, &over.VoiceExamples},
		{&base.Complaints, &over.Complaints},
	} {
		if len(*p.src) > 0 {
			*p.dst = *p.src
		}
	}
	if len(over.Competitors) > 0 {
		base.Competitors = over.Competitors
	}
	return base
}

// bounded trims the brief to the brand context limits: an item over the limit is dropped, a long
// text is cut.
func (b ForeverBrandDefault) bounded() ForeverBrandDefault {
	cut := func(s string, n int) string {
		s = strings.TrimSpace(s)
		if len(s) <= n {
			return s
		}
		r := []rune(s)
		for len(string(r)) > n {
			r = r[:len(r)-1]
		}
		return strings.TrimSpace(string(r))
	}
	list := func(in []string) []string {
		out := make([]string, 0, len(in))
		for _, s := range in {
			if s = strings.TrimSpace(s); s != "" && len(s) <= brandItemLen && len(out) < brandListLen {
				out = append(out, s)
			}
		}
		return out
	}
	b.Positioning = cut(b.Positioning, brandTextLen)
	b.Voice = cut(b.Voice, brandTextLen)
	b.MarketResearch = cut(b.MarketResearch, brandTextLen)
	b.Audience, b.Offers, b.Proof = list(b.Audience), list(b.Offers), list(b.Proof)
	b.Objections, b.VoiceExamples = list(b.Objections), list(b.VoiceExamples)
	b.Complaints = list(b.Complaints)
	comps := make([]Competitor, 0, len(b.Competitors))
	for _, c := range b.Competitors {
		c.Name, c.Domain = strings.TrimSpace(c.Name), strings.TrimSpace(c.Domain)
		if c.Name != "" && len(c.Name) <= brandItemLen && len(comps) < brandMaxComps {
			comps = append(comps, c)
		}
	}
	b.Competitors = comps
	return b
}

// ForeverBrand is the current shared Forever brand brief.
func ForeverBrand() ForeverBrandDefault {
	if s := loaded.Load(); s != nil && s.brand != nil {
		return *s.brand
	}
	return codeBrand()
}

// value is a brief field in the generic shape stored in metadata.
func (b ForeverBrandDefault) value(field string) any {
	switch field {
	case "positioning":
		return b.Positioning
	case "voice":
		return b.Voice
	}
	var l []string
	switch field {
	case "audience":
		l = b.Audience
	case "offers":
		l = b.Offers
	case "proof":
		l = b.Proof
	case "objections":
		l = b.Objections
	case "voice_examples":
		l = b.VoiceExamples
	}
	out := make([]any, len(l))
	for i, s := range l {
		out[i] = s
	}
	return out
}

// legacyOnboardingOffers are the featured product names onboarding copied into offers until it
// stopped copying (2026-12-02). I froze them here because the featured list has since grown
// (2026-12-04), and a tenant holding this older copy still got it from the default.
var legacyOnboardingOffers = []string{"Aloe Vera Gel", "Arctic Sea", "Forever Kids", "Avocado Soap", "Bright Toothgel", "Forever Deodorant", "Aloe Lips"}

// legacyBrandCopy: onboarding used to copy the Forever bio into positioning and the featured
// product names into offers. A tenant still holding that copy got it from the default.
func legacyBrandCopy(field string, v any) bool {
	switch field {
	case "positioning":
		s, _ := v.(string)
		s = strings.TrimSpace(s)
		if s == "" {
			return false
		}
		bio, _ := Forever("bio").(string)
		return s == strings.TrimSpace(DefaultFBOBio) || s == strings.TrimSpace(bio)
	case "offers":
		got := strList(v)
		if len(got) == 0 {
			return false
		}
		for _, names := range [][]string{legacyOnboardingOffers, featuredNames(DefaultFLPOfferings), featuredNamesAny(Forever("offerings"))} {
			if equalStrings(got, names) {
				return true
			}
		}
	}
	return false
}

// IsBrandDefault: v is the shared brief's value for field, or an old onboarding copy of the
// Forever defaults. Empty values are never defaults.
func IsBrandDefault(field string, v any) bool {
	if isEmpty(v) {
		return false
	}
	def := ForeverBrand().value(field)
	if s, ok := v.(string); ok {
		ds, _ := def.(string)
		if strings.TrimSpace(s) == strings.TrimSpace(ds) {
			return true
		}
	} else if equalStrings(strList(v), strList(def)) {
		return true
	}
	return legacyBrandCopy(field, v)
}

// MergeBrand resolves a Forever tenant's stored brand context over the shared brief, field by
// field: the tenant's own non-empty value wins, otherwise the field is inherited. It returns the
// merged map and the inherited field names. Any other tenant gets its stored context unchanged.
func MergeBrand(t *ent.Tenant, stored map[string]any) (map[string]any, []string) {
	out := make(map[string]any, len(stored)+8)
	for k, v := range stored {
		out[k] = v
	}
	var inherited []string
	// A business in a country with a naming default gets it until it picks its own (owner,
	// 2026-12-02: Kenyan businesses default to a mix of Kenyan names, never blank).
	if style := regionalActorStyle(t); style != "" && isEmpty(out["actor_name_style"]) {
		out["actor_name_style"] = style
		inherited = append(inherited, "actor_name_style")
	}
	// Kenyans mix English and Swahili when they talk, so ads, posts and voice-overs default to that
	// mix for a Kenyan business until it picks a language (owner, 2026-12-03).
	if regionalActorStyle(t) == "mixed" && isEmpty(out["ad_language"]) {
		out["ad_language"] = "mix"
		inherited = append(inherited, "ad_language")
	}
	if t == nil || !isFLP(t) {
		return out, inherited
	}
	b := ForeverBrand()
	for _, f := range append(append([]string{}, BrandTextFields...), BrandListFields...) {
		v := out[f]
		if !isEmpty(v) && !IsBrandDefault(f, v) {
			continue
		}
		def := b.value(f)
		if isEmpty(def) {
			continue
		}
		out[f] = def
		inherited = append(inherited, f)
	}
	return out, inherited
}

// regionalActorStyles is the default naming style for on-screen people by the business's country
// (marketingos.ActorNameStyles values).
var regionalActorStyles = map[string]string{"KE": "mixed"}

// regionalActorStyle is the tenant's default naming style: by its country, else by its WhatsApp
// number's country code; "" when there is none.
func regionalActorStyle(t *ent.Tenant) string {
	if t == nil {
		return ""
	}
	if t.Country != nil {
		if s := regionalActorStyles[strings.ToUpper(strings.TrimSpace(*t.Country))]; s != "" {
			return s
		}
	}
	if t.WhatsappNumber != nil && strings.HasPrefix(strings.TrimPrefix(*t.WhatsappNumber, "+"), "254") {
		return regionalActorStyles["KE"]
	}
	return ""
}

// StripBrand removes from a Forever tenant's brand context patch every value equal to the shared
// brief (or an old copy of it), so a save stores only the tenant's own changes. It reports the
// fields it emptied.
func StripBrand(t *ent.Tenant, patch map[string]any) []string {
	if t == nil || !isFLP(t) {
		return nil
	}
	var stripped []string
	for _, f := range BrandTextFields {
		if v, ok := patch[f]; ok && IsBrandDefault(f, v) {
			patch[f] = ""
			stripped = append(stripped, f)
		}
	}
	for _, f := range BrandListFields {
		if v, ok := patch[f]; ok && IsBrandDefault(f, v) {
			patch[f] = []any{}
			stripped = append(stripped, f)
		}
	}
	return stripped
}

// SharedCompetitors are the competitor names and domains a Forever tenant inherits while its own
// list is empty; nil for any other tenant or a tenant with its own list.
func SharedCompetitors(t *ent.Tenant, own []string) []Competitor {
	if t == nil || !isFLP(t) || len(own) > 0 {
		return nil
	}
	return ForeverBrand().Competitors
}

// SharedCompetitorNames are the shared competitors' names for a Forever tenant with no list of its own.
func SharedCompetitorNames(t *ent.Tenant, own []string) []string {
	var out []string
	for _, c := range SharedCompetitors(t, own) {
		out = append(out, c.Name)
	}
	return out
}

// SharedComplaints are the market's customer complaints a Forever tenant inherits while its own
// list is empty; nil otherwise.
func SharedComplaints(t *ent.Tenant, own []string) []string {
	if t == nil || !isFLP(t) || len(own) > 0 {
		return nil
	}
	return append([]string(nil), ForeverBrand().Complaints...)
}

// IsFLP reports whether the tenant is a Forever distributor.
func IsFLP(t *ent.Tenant) bool { return t != nil && isFLP(t) }

func featuredNames(list []FLPOffering) []string {
	out := make([]string, 0, len(list))
	for _, o := range list {
		out = append(out, o.Name)
	}
	return out
}

func featuredNamesAny(v any) []string {
	list, _ := v.([]any)
	out := make([]string, 0, len(list))
	for _, e := range list {
		if m, ok := e.(map[string]any); ok {
			if n, _ := m["name"].(string); strings.TrimSpace(n) != "" {
				out = append(out, strings.TrimSpace(n))
			}
		}
	}
	return out
}

// FeaturedOfferingNames are the names of the tenant's featured products after inheritance.
func FeaturedOfferingNames(t *ent.Tenant) []string {
	return featuredNamesAny(Meta(t)["offerings"])
}

// FeaturedOffering is one featured product with what it is, in the brand's own words.
type FeaturedOffering struct {
	Name, Description string
}

// FeaturedOfferings are the tenant's featured products after inheritance, each with its
// description. A name on its own ("Kids Chewables") leaves a writer to guess what is sold.
func FeaturedOfferings(t *ent.Tenant) []FeaturedOffering {
	list, _ := Meta(t)["offerings"].([]any)
	out := make([]FeaturedOffering, 0, len(list))
	for _, e := range list {
		m, ok := e.(map[string]any)
		if !ok {
			continue
		}
		name, _ := m["name"].(string)
		if name = strings.TrimSpace(name); name == "" {
			continue
		}
		desc, _ := m["description"].(string)
		out = append(out, FeaturedOffering{Name: name, Description: strings.TrimSpace(desc)})
	}
	return out
}

func strList(v any) []string {
	var out []string
	switch x := v.(type) {
	case []string:
		for _, s := range x {
			if s = strings.TrimSpace(s); s != "" {
				out = append(out, s)
			}
		}
	case []any:
		for _, e := range x {
			if s, ok := e.(string); ok && strings.TrimSpace(s) != "" {
				out = append(out, strings.TrimSpace(s))
			}
		}
	}
	return out
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) || len(a) == 0 {
		return false
	}
	for i := range a {
		if !strings.EqualFold(a[i], b[i]) {
			return false
		}
	}
	return true
}

func isEmpty(v any) bool {
	switch x := v.(type) {
	case nil:
		return true
	case string:
		return strings.TrimSpace(x) == ""
	}
	return len(strList(v)) == 0
}
