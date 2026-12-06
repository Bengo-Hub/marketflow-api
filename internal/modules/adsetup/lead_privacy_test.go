package adsetup

import (
	"testing"

	"github.com/bengobox/marketflow-api/internal/ent"
)

// A lead form shows the business's own policy first, then the link approved for the account, and
// Codevertex's general policy only when there is neither.
func TestLeadPrivacyOrder(t *testing.T) {
	const own, approved, kept = "https://hadia.example/legal/privacy", "https://approved.example/privacy", "https://kept.example/privacy"
	const general = "https://accounts.codevertexafrica.com/privacy"
	for _, c := range []struct {
		name, own, approved, kept, want string
		general                         bool
	}{
		{"own wins", own, approved, kept, own, false},
		{"approved next", "", approved, kept, approved, false},
		{"kept next", "", "", kept, kept, false},
		{"general last", "", "", "", general, true},
		{"a link that is not https is skipped", "http://hadia.example/privacy", "", "", general, true},
	} {
		tn := &ent.Tenant{Metadata: map[string]any{"privacy_url": c.own}}
		a := &ent.ConnectedAccount{Metadata: map[string]any{metaLeadFormPrivacy: c.kept}}
		if got, g := leadPrivacy(tn, c.approved, a); got != c.want || g != c.general {
			t.Errorf("%s: got %q general=%v, want %q general=%v", c.name, got, g, c.want, c.general)
		}
	}
}
