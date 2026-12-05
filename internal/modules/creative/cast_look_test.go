package creative

import "testing"

func TestCastLookIn(t *testing.T) {
	cases := []struct{ country, setting, want string }{
		{"KE", "", "Black Kenyan"},
		{"", "", ""},
		{"FR", "", ""},
		{"KE", `{"ke":"Black Kenyan and Kenyan Indian"}`, "Black Kenyan and Kenyan Indian"},
		{"UG", `{"KE":"x"}`, "Black Ugandan"},
		{"KE", `not json`, "Black Kenyan"},
		{"FR", `{"FR":"French"}`, "French"},
	}
	for _, c := range cases {
		if got := castLookIn(c.country, c.setting); got != c.want {
			t.Errorf("castLookIn(%q, %q) = %q, want %q", c.country, c.setting, got, c.want)
		}
	}
}
