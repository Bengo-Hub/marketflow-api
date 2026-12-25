package creative

import (
	"context"
	"strings"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/platform/shareddefaults"
)

// BrandSayKey is the tenant metadata key (saved on the profile page, private) for how the brand
// name is said aloud, for example "Code-ver-tex" (owner, 2026-12-24). marketflow-ai's last voice
// fallback, Seed Audio, reads words from a prompt and misheard "Codevertex" as "Codvetex"; it
// is told to say the brand this way. ElevenLabs reads the script as written.
const BrandSayKey = "brand_say"

// maxBrandSay caps the hint the voice prompt carries.
const maxBrandSay = 60

// brandSayFor is the tenant's saved way to say its brand, or "".
func brandSayFor(ctx context.Context, db *ent.Client, tenantID uuid.UUID) string {
	t, err := db.Tenant.Get(ctx, tenantID)
	if err != nil {
		return ""
	}
	return truncateRunes(strings.Join(strings.Fields(shareddefaults.Str(t, BrandSayKey)), " "), maxBrandSay)
}
