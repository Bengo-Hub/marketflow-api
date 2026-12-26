package adconversions

import "testing"

func TestTikTokEventName(t *testing.T) {
	cases := []struct {
		settings map[string]any
		name     string
		want     string
	}{
		{nil, NewLead, "Lead"},
		{nil, Lead, "CompleteRegistration"},
		{nil, Booking, "Schedule"},
		{nil, Purchase, "Purchase"},
		{nil, "Unknown", ""},
		// A business may rename one and switch another off.
		{map[string]any{Lead: "Contact"}, Lead, "Contact"},
		{map[string]any{Lead: "Contact"}, NewLead, "Lead"},
		// A business that keeps a legacy name still gets it.
		{map[string]any{NewLead: "SubmitForm"}, NewLead, "SubmitForm"},
		{map[string]any{Booking: ""}, Booking, ""},
		{map[string]any{Booking: 3}, Booking, ""},
	}
	for _, c := range cases {
		if got := TikTokEventName(c.settings, c.name); got != c.want {
			t.Errorf("TikTokEventName(%v, %q) = %q, want %q", c.settings, c.name, got, c.want)
		}
	}
}

func TestFromTikTok(t *testing.T) {
	if !FromTikTok(Event{Ttclid: "x"}) || !FromTikTok(Event{LeadSource: "tiktok_ad"}) {
		t.Fatal("a TikTok click id or a TikTok ad lead belongs to TikTok")
	}
	if FromTikTok(Event{Fbclid: "f", LeadSource: "meta_ad"}) || FromTikTok(Event{Gclid: "g"}) {
		t.Fatal("other platforms' leads are not TikTok's")
	}
}
