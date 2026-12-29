package marketingos

import "testing"

func TestCleanDomain(t *testing.T) {
	cases := map[string]string{
		"":                          "",
		"zoho.com":                  "zoho.com",
		"https://www.Zoho.com/one/": "zoho.com",
		"  www.odoo.com  ":          "odoo.com",
	}
	for in, want := range cases {
		got, err := cleanDomain(in)
		if err != nil || got != want {
			t.Errorf("cleanDomain(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	if _, err := cleanDomain("not a site"); err == nil {
		t.Error("a plain word was accepted")
	}
}

func TestMarketResearchShowsDomainAndErrors(t *testing.T) {
	meta := map[string]any{
		CompetitorScanKey: map[string]any{"competitors": []any{
			map[string]any{"query": "Zoho One", "domain": "zoho.com", "region": "anywhere", "winners": []any{}},
			map[string]any{"query": "Odoo", "error": "serpapi: blocked", "winners": []any{}},
			map[string]any{"query": "Sage", "pending": true, "winners": []any{}},
		}},
		CompetitorDomainsKey: map[string]any{"odoo": "odoo.com"},
		CompetitorsKey:       []any{"zoho one", "Odoo", "Sage", "Added today"},
	}
	got := marketResearch(meta)
	if len(got) != 4 || !got[3].Pending || got[3].Query != "Added today" || got[3].Winners == nil {
		t.Fatalf("a name added since the scan shows as waiting: %+v", got)
	}
	if got[0].Domain != "zoho.com" || got[0].Region != "anywhere" || got[0].DomainSet {
		t.Fatalf("resolved: %+v", got[0])
	}
	if got[1].Error == "" || got[1].Domain != "odoo.com" || !got[1].DomainSet {
		t.Fatalf("error and owner domain: %+v", got[1])
	}
	if !got[2].Pending {
		t.Fatalf("pending: %+v", got[2])
	}
}
