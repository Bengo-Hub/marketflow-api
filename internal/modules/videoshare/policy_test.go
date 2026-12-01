package videoshare

import "testing"

func TestPairAllowed(t *testing.T) {
	p := defaults().normalise()
	if !p.PairAllowed("codevertex", "codevertex-demo") {
		t.Fatal("the default pair must share")
	}
	if p.PairAllowed("codevertex-demo", "codevertex") || p.PairAllowed("acme", "codevertex-demo") {
		t.Fatal("only the listed direction and pair")
	}
	if p.PairAllowed("codevertex", "codevertex") {
		t.Fatal("never with itself")
	}
	p.Pairs = []string{"codevertex>*", " *>Partner "}
	if !p.PairAllowed("Codevertex", "anyone") || !p.PairAllowed("acme", "partner") || p.PairAllowed("acme", "other") {
		t.Fatal("wildcards")
	}
	p.Mode = ModeOpen
	if !p.PairAllowed("a", "b") || p.PairAllowed("", "b") {
		t.Fatal("open mode")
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
