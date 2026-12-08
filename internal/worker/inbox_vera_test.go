package worker

import "testing"

func TestContactDetails(t *testing.T) {
	cases := []struct{ in, email, phone string }{
		{"Reach me at jane.w@example.co.ke please", "jane.w@example.co.ke", ""},
		{"my number is 0712 345 678", "", "0712345678"},
		{"call +254-712-345-678 or mail a@b.io", "a@b.io", "+254712345678"},
		{"they are 10 and 12", "", ""},
		{"price is 15000 for 3 months", "", ""},
	}
	for _, c := range cases {
		e, p := contactDetails(c.in)
		if e != c.email || p != c.phone {
			t.Errorf("contactDetails(%q) = %q %q, want %q %q", c.in, e, p, c.email, c.phone)
		}
	}
}

func TestShowsIntent(t *testing.T) {
	for text, want := range map[string]bool{
		"can I book a demo on Friday?":   true,
		"I want to enroll my son":        true,
		"my email is jane@example.com":   true,
		"hello, love what you are doing": false,
		"what time do you close":         false,
	} {
		if got := showsIntent("question", text); got != want {
			t.Errorf("showsIntent(%q) = %v, want %v", text, got, want)
		}
	}
	if !showsIntent("buyer_price", "how much") {
		t.Error("a buyer tag is intent")
	}
}

func TestBestLinkFollowsTheAsk(t *testing.T) {
	vars := map[string]any{"booking_link": "https://mf/book/x", "profile_link": "https://x.example"}
	if got := bestLink(vars, "can I book a call tomorrow?"); got != "https://mf/book/x" {
		t.Fatalf("a booking ask gets the booking page: %q", got)
	}
	if got := bestLink(vars, "how much is the course?"); got != "https://x.example" {
		t.Fatalf("a price question gets the public link: %q", got)
	}
	if got := bestLink(map[string]any{"booking_link": "https://mf/book/x"}, "price?"); got != "https://mf/book/x" {
		t.Fatalf("no public link falls back to booking: %q", got)
	}
}
