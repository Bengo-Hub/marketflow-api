package creative

import "testing"

// A video ad's end card takes a short headline from a long offering name (Hadia, 2026-12-04).
func TestShortHeadline(t *testing.T) {
	for in, want := range map[string]string{
		"Gift list plus cash funds (honeymoon, home deposit, school fees) with a target and progress bar": "Gift list plus cash funds",
		"Aloe Vera Gel 1 litre":             "Aloe Vera Gel 1 litre",
		"Weekend sale - 20% off everything": "Weekend sale",
		"M-Pesa gifts: from abroad":         "M-Pesa gifts",
		"Premium handmade shea butter body lotion for very dry skin and cracked heels": "Premium handmade shea butter body lotion",
	} {
		if got := shortHeadline(in); got != want {
			t.Errorf("shortHeadline(%q) = %q, want %q", in, got, want)
		}
	}
}
