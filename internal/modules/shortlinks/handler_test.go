package shortlinks

import "testing"

func TestWebLinkOnlyAllowsHTTPLinksWithAHost(t *testing.T) {
	for _, ok := range []string{"https://example.com/x", "http://example.com", " https://shop.example.co.ke/p?a=1 "} {
		if !webLink(ok) {
			t.Errorf("%q should be allowed", ok)
		}
	}
	for _, bad := range []string{"javascript:alert(1)", "data:text/html,x", "//evil.example", "/local/path", "whatsapp://send", "https://", ""} {
		if webLink(bad) {
			t.Errorf("%q should be refused", bad)
		}
	}
}
