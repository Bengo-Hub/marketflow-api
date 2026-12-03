package creative

import (
	"strings"

	"github.com/bengobox/marketflow-api/internal/ent"
)

// briefFacts are the brief's offering facts sent with a poster, moving poster or video ad, so
// marketflow-ai's words check reads the same facts the script writer was given (offeringFacts),
// plus the offering's name (owner, 2026-12-03: "8 weeks, KES 8,000" on a course that is 8 weeks
// and KES 8,000 was refused as unsupported, because the check only saw the brand context).
func briefFacts(b *ent.CreativeBrief) string {
	if b == nil {
		return ""
	}
	name := strings.TrimSpace(str(b.Offering["name"]))
	if name == "" {
		name = strings.TrimSpace(b.Title)
	}
	facts := offeringFacts(b.Offering)
	if name == "" {
		return facts
	}
	if facts == "" {
		return "Offering: " + name
	}
	return "Offering: " + name + "\n" + facts
}
