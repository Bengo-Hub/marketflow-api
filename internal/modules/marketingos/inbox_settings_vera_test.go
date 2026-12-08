package marketingos

import "testing"

// The tenant's own choice wins; without one the platform default applies; unset means on.
func TestVeraDMOn(t *testing.T) {
	cases := []struct {
		meta     map[string]any
		platform string
		want     bool
	}{
		{map[string]any{}, "", true},
		{map[string]any{}, "off", false},
		{map[string]any{}, "ON", true},
		{map[string]any{InboxVeraDMKey: true}, "off", true},
		{map[string]any{InboxVeraDMKey: false}, "on", false},
	}
	for _, c := range cases {
		if got := VeraDMOn(c.meta, c.platform); got != c.want {
			t.Errorf("VeraDMOn(%v, %q) = %v, want %v", c.meta, c.platform, got, c.want)
		}
	}
	// Saving "inherit" (nil) removes the key, so the platform default applies again.
	if v := inboxOverrideValues(Settings{})[InboxVeraDMKey]; v != nil {
		t.Fatalf("an unset choice must save as nil, got %v", v)
	}
}
