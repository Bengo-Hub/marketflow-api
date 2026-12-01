package searchthemes

import (
	"strings"
	"testing"
)

func TestCandidatesAndPick(t *testing.T) {
	in := Input{Name: "Codevertex", Services: []string{"School ERP", "Best POS system"}, PageTitles: []string{"Accounting Software."},
		City: "Nairobi", CountryCode: "ke", Extra: []string{"fees management software", "visit https://x.test"}}
	cands := Candidates(in)
	want := []string{"school erp", "best pos system", "school erp nairobi", "school erp kenya", "school erp near me"}
	for i, w := range want {
		if cands[i] != w {
			t.Fatalf("candidate %d = %q, want %q (all %v)", i, cands[i], w, cands)
		}
	}
	picked := Pick(cands, map[string]bool{"school erp": true}, 50)
	joined := strings.Join(picked, "|")
	for _, p := range picked {
		if p == "school erp" || strings.Contains(p, "best") || strings.Contains(p, "https") {
			t.Fatalf("picked %v holds %q (held, risky or refused)", picked, p)
		}
	}
	for _, good := range []string{"school erp nairobi", "accounting software", "codevertex", "fees management software"} {
		if !strings.Contains(joined, good) {
			t.Fatalf("picked %v lacks %q", picked, good)
		}
	}
	if n := len(Pick(cands, nil, 2)); n != 2 {
		t.Fatalf("need 2 gave %d", n)
	}
}

func TestSafe(t *testing.T) {
	for theme, ok := range map[string]bool{"school erp kenya": true, "free trial software": false, "guaranteed results": false,
		"crypto wallet": false, "a&b plumbing": true, "bad_theme": false} {
		if Safe(theme) != ok {
			t.Errorf("Safe(%q) != %v", theme, ok)
		}
	}
}
