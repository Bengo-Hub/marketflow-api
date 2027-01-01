package videoshare

import (
	"testing"

	"github.com/bengobox/marketflow-api/internal/ent"
)

func shop(slug, kind string) *ent.Tenant { return &ent.Tenant{Slug: slug, BusinessType: kind} }

func TestPairAllowed(t *testing.T) {
	p := defaults().normalise()
	p.Mode = ModePairs
	pair := func(a, b string) bool { return p.PairAllowed(shop(a, "flp"), shop(b, "flp")) }
	if !pair("codevertex", "codevertex-demo") {
		t.Fatal("the default pair must share")
	}
	if pair("codevertex-demo", "codevertex") || pair("acme", "codevertex-demo") {
		t.Fatal("only the listed direction and pair")
	}
	if pair("codevertex", "codevertex") {
		t.Fatal("never with itself")
	}
	p.Pairs = []string{"codevertex>*", " *>Partner "}
	if !pair("Codevertex", "anyone") || !pair("acme", "partner") || pair("acme", "other") {
		t.Fatal("wildcards")
	}
	p.Mode = ModeOpen
	if !pair("a", "b") || pair("", "b") {
		t.Fatal("open mode")
	}
}

// Owner, 2027-01-01: "only businesses with similar use cases should share videos".
func TestSimilarBusinessesShare(t *testing.T) {
	p := defaults().normalise()
	if p.Mode != ModeSimilar {
		t.Fatalf("default mode %q", p.Mode)
	}
	for _, c := range []struct {
		why, a, b string
		want      bool
	}{
		{"two Forever distributors", "flp", "flp", true},
		{"shop and online shop", "retail", "ecommerce", true},
		{"hotel and restaurant", "hospitality", "restaurant", true},
		{"distributor and software", "saas", "flp", false},
		{"restaurant and shop, each in another group", "restaurant", "retail", false},
		{"two that say nothing about themselves", "generic", "generic", false},
		{"no type at all", "", "", false},
	} {
		if got := p.PairAllowed(shop("a", c.a), shop("b", c.b)); got != c.want {
			t.Errorf("%s: %v", c.why, got)
		}
	}
	if !p.PairAllowed(shop("codevertex", "saas"), shop("codevertex-demo", "generic")) {
		t.Error("a listed pair shares whatever its types")
	}
	if p.PairAllowed(shop("a", "flp"), shop("a", "flp")) {
		t.Error("never with itself")
	}
}

func TestPolicyBounds(t *testing.T) {
	p := Policy{Mode: "anything", MaxPending: 0, RequestsPerDay: 1000, ShareDays: 30}.normalise()
	d := defaults()
	if p.Mode != ModePairs || p.MaxPending != d.MaxPending || p.RequestsPerDay != d.RequestsPerDay || p.ShareDays != 30 {
		t.Fatalf("%+v", p)
	}
}

func TestShareCodes(t *testing.T) {
	for i := 0; i < 50; i++ {
		c, err := newCode()
		if err != nil {
			t.Fatal(err)
		}
		got, ok := asCode(c)
		if !ok || got != c {
			t.Fatalf("%s -> %s %v", c, got, ok)
		}
	}
	if got, ok := asCode(" vs-7kq4 x9pm "); !ok || got != "VS-7KQ4-X9PM" {
		t.Fatalf("%s %v", got, ok)
	}
	for _, bad := range []string{"codevertex", "VS-0000-0000", "VS-7KQ4-X9P", "XX-7KQ4-X9PM"} {
		if _, ok := asCode(bad); ok {
			t.Fatalf("%s read as a code", bad)
		}
	}
}
