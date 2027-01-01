package assistant

import "testing"

func TestFor(t *testing.T) {
	for _, c := range []struct {
		kind, business string
		chosen         any
		line           string
	}{
		// A Forever distributor: the person speaks for their business.
		{"flp", "Amani Health & Glow", nil, "Amani from Health & Glow"},
		{"flp", "Amani - Health & Glow", nil, "Amani from Health & Glow"},
		{"FLP", "  Amani   Wellness ", nil, "Amani from Wellness"},
		{"flp", "Amani's Aloe Shop", nil, "Amani from Amani's Aloe Shop"},
		{"flp", "Amani Otieno Health Store", nil, "Amani from Amani Otieno Health Store"},
		{"flp", "Mrs. Amani Health & Glow", nil, "Amani from Health & Glow"},
		// The business is the person.
		{"flp", "Amani Otieno", nil, "Amani, your Forever Health & Wellness Coach"},
		{"flp", "AMANI OTIENO", nil, "Amani, your Forever Health & Wellness Coach"},
		{"flp", "Mr. Brian M FBO", nil, "Brian, your Forever Health & Wellness Coach"},
		{"flp", "Amani FBO", nil, "Amani, your Forever Health & Wellness Coach"},
		{"flp", "Vera Atieno", nil, "Vera, your Forever Health & Wellness Coach"},
		// Nobody is named.
		{"flp", "The FBO Health & Wellness Coach", nil, "Vera from The FBO Health & Wellness Coach"},
		{"flp", "FBO 254000000000", nil, "Vera from FBO 254000000000"},
		{"flp", "Golden Glow", nil, "Vera from Golden Glow"},
		{"flp", "254000000000", nil, "Vera from 254000000000"},
		// Every other business: Vera, and the name as people say it.
		{"restaurant", "THE CORNER CAFE LIMITED", nil, "Vera from The Corner Cafe"},
		{"generic", "BOI ENTERPRISES", nil, "Vera from BOI Enterprises"},
		{"generic", "MCCL", nil, "Vera from MCCL"},
		{"generic", "Amani Cosmetics", nil, "Vera from Amani Cosmetics"},
		{"generic", "Lake Roads Authority (LRA)", nil, "Vera from Lake Roads Authority (LRA)"},
		{"", "Bean &amp; Leaf, Ltd", nil, "Vera from Bean & Leaf"},
		{"generic", "", nil, "Vera"},
		// The name a business chose comes first.
		{"generic", "Amani Cosmetics", " Zuri ", "Zuri from Amani Cosmetics"},
		{"flp", "Amani Health & Glow", "Zuri", "Zuri from Amani Health & Glow"},
		{"flp", "Amani Health & Glow", "amani", "amani from Health & Glow"},
		{"flp", "The FBO Health Coach", "Zuri", "Zuri from The FBO Health Coach"},
		// What cannot be a name is left out.
		{"generic", "Amani Cosmetics", "<b>Zuri</b>", "Vera from Amani Cosmetics"},
		{"generic", "Amani Cosmetics", 7, "Vera from Amani Cosmetics"},
	} {
		if got := For(c.kind, c.business, c.chosen); got.Line != c.line {
			t.Errorf("For(%q, %q, %v) = %q, want %q", c.kind, c.business, c.chosen, got.Line, c.line)
		}
	}
}
