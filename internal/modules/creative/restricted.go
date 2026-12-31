package creative

import (
	"regexp"
	"sort"
	"strings"
)

// Restricted categories (gate G1): ads the platforms review more strictly. A hit
// does not block the poster; it is recorded on the version
// (metadata.restricted_categories) so the reviewer sees it before approving
// and the ad publisher can apply the stricter targeting rules (age limits,
// special ad categories).
// The owner's Restricted Categories for auto-publish (2026-11-14) are health, medicine and weight
// loss; alcohol, tobacco and betting; finance and credit; politics and children's products. A
// hit makes an autopilot video wait for a person.
var restrictedTerms = map[string][]string{
	"health": {"cure", "cures", "treat", "treats", "heal", "heals", "weight loss", "lose weight", "slimming", "diabetes", "cancer",
		"hypertension", "detox", "miracle", "guaranteed results", "medicine", "medicines", "tablets", "capsules", "supplement",
		"supplements", "pharmacy", "prescription", "dawa"},
	"finance": {"loan", "loans", "credit", "invest", "investment", "returns", "forex", "crypto", "double your money", "guaranteed income",
		"earn per day", "insurance", "mkopo", "mikopo"},
	"alcohol":   {"beer", "wine", "whisky", "whiskey", "vodka", "gin", "spirits", "liquor", "happy hour"},
	"tobacco":   {"cigarette", "cigarettes", "tobacco", "shisha", "hookah", "vape", "vapes", "vaping", "e-cigarette", "nicotine", "snus"},
	"betting":   {"bet", "betting", "jackpot", "odds", "casino", "sportpesa", "gamble"},
	"politics":  {"vote", "election", "campaign rally", "candidate", "party manifesto"},
	"children":  {"for kids", "for children", "for babies", "for toddlers", "baby formula", "infant formula", "kids toys", "watoto"},
	"education": {"guaranteed job", "certified in", "accredited", "100% pass"},
	// What Meta ("Drugs and Pharmaceuticals", "Weapons, Ammunition or Explosives") and Google
	// ("Dangerous products or services") refuse everywhere, read 2026-12-31. Nobody may override
	// these two, so only words that mean nothing else are here: "weed", "CBD" (Nairobi's centre),
	// "gun" (glue, spray, massage), "explosive" and "fireworks" are not.
	"drugs": {"marijuana", "cannabis", "bhang", "hashish", "cocaine", "heroin", "methamphetamine", "crystal meth", "mdma", "ecstasy pills",
		"lsd", "ketamine", "magic mushrooms"},
	"weapons": {"firearm", "firearms", "handgun", "handguns", "pistols", "rifle", "rifles", "shotgun", "shotguns", "ammunition", "ammo",
		"grenades", "explosives", "pepper spray", "taser", "tasers", "stun gun", "stun guns"},
}

// restrictedUnless frees a text from a category: getting off drugs and toy weapons may be advertised.
var restrictedUnless = map[string]*regexp.Regexp{
	"drugs":   regexp.MustCompile(`(?i)\b(addiction|addicted|rehab|rehabilitation|recovery|awareness|prevention|say no)\b`),
	"weapons": regexp.MustCompile(`(?i)\b(toy|toys|water pistols|nerf|safety training)\b`),
}

var restrictedRe = func() map[string]*regexp.Regexp {
	out := make(map[string]*regexp.Regexp, len(restrictedTerms))
	for cat, terms := range restrictedTerms {
		quoted := make([]string, len(terms))
		for i, t := range terms {
			quoted[i] = regexp.QuoteMeta(t)
		}
		out[cat] = regexp.MustCompile(`(?i)\b(` + strings.Join(quoted, "|") + `)\b`)
	}
	return out
}()

// RestrictedCategories lists the restricted categories the texts touch, sorted. The autopilot's
// hold list uses it: a tenant that keeps a category for its own approval has every offering whose
// name, category or description touches it wait for a person.
func RestrictedCategories(texts ...string) []string { return restrictedCategories(texts...) }

// RestrictedCategoryKeys are the restricted category keys, sorted (custom_agents.RestrictedHoldKeys
// and the Studio's "Always ask me first for" list use the same keys).
func RestrictedCategoryKeys() []string {
	keys := make([]string, 0, len(restrictedTerms))
	for k := range restrictedTerms {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// restrictedCategories lists the categories the texts touch, sorted.
func restrictedCategories(texts ...string) []string {
	joined := strings.Join(texts, "\n")
	var hits []string
	for cat, re := range restrictedRe {
		if unless := restrictedUnless[cat]; re.MatchString(joined) && (unless == nil || !unless.MatchString(joined)) {
			hits = append(hits, cat)
		}
	}
	sort.Strings(hits)
	return hits
}
