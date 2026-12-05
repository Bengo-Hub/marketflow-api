package creative

import (
	"strings"
	"testing"
)

// The owner's words from the Studio box are a key a person may set, cleaned and capped, and they
// reach the script writer's facts first (owner, 2026-12-04).
func TestOwnerRequestReachesTheScriptFacts(t *testing.T) {
	meta := personBriefMetadata(map[string]any{metaRequest: "  A Christmas ruracio ad\n for relatives abroad  ", "source": "forged"})
	if meta[metaRequest] != "A Christmas ruracio ad for relatives abroad" || meta["source"] != nil {
		t.Fatalf("person metadata = %v", meta)
	}
	if personBriefMetadata(map[string]any{metaRequest: 42}) != nil || personBriefMetadata(map[string]any{metaRequest: "   "}) != nil {
		t.Fatal("a request that is not words is dropped")
	}
	long := personBriefMetadata(map[string]any{metaRequest: strings.Repeat("a", 900)})
	if n := len([]rune(long[metaRequest].(string))); n != maxRequestRunes {
		t.Fatalf("request kept %d runes, want %d", n, maxRequestRunes)
	}

	got := withOwnerRequest("Price: KES 850", map[string]any{metaRequest: "Show a couple at their ruracio"})
	if !strings.HasPrefix(got, "The owner's request in their own words") || !strings.Contains(got, "Show a couple at their ruracio\nPrice: KES 850") {
		t.Fatalf("facts = %q", got)
	}
	if withOwnerRequest("Price: KES 850", nil) != "Price: KES 850" {
		t.Fatal("no request leaves the facts as they are")
	}
}

// A service is told apart from a boxed product, so the writer shows people using it instead of
// "the service photo on a shelf" (Hadia's video, 2026-12-04).
func TestOfferingFactsNameAService(t *testing.T) {
	if got := offeringFacts(map[string]any{"type": "SERVICE", "name": "Gift registry"}); !strings.Contains(got, "It is a service") {
		t.Fatalf("service facts = %q", got)
	}
	if got := offeringFacts(map[string]any{"type": "GOODS", "price": 850.0}); strings.Contains(got, "service") {
		t.Fatalf("goods facts = %q", got)
	}
}
