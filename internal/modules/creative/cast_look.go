package creative

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
)

// Casting by market (owner, 2026-12-05): a Kenyan brand's storyboard came back with white people
// because no prompt named the market, and models draw their own default. Every script, still,
// actor, clip and poster call now carries "people", the look of the people in the brand's market,
// and marketflow-ai writes it into each prompt with people in it (media.Who, team People).
//
// CastLookKey is a free-text override, tenant first then platform ("Black Kenyan and Kenyan
// Indian"): a business whose customers are not the country's majority sets its own. Without it
// the tenant's country picks the line from CastLookByCountryKey (JSON, platform), else the
// defaults below. An unknown country sends nothing, so no look is ever guessed.
const (
	CastLookKey          = "creative.cast_look"
	CastLookByCountryKey = "creative.cast_look_by_country"
)

// defaultCastLook is the look by ISO country code while the platform sets none.
var defaultCastLook = map[string]string{
	"KE": "Black Kenyan", "UG": "Black Ugandan", "TZ": "Black Tanzanian", "RW": "Black Rwandan",
	"NG": "Black Nigerian", "GH": "Black Ghanaian", "ZA": "South African, mostly Black",
}

// castLookFor is the people line for the tenant's prompts; "" when unknown.
func castLookFor(ctx context.Context, db *ent.Client, tenantID uuid.UUID) string {
	return byMarket(ctx, db, tenantID, CastLookKey, CastLookByCountryKey, defaultCastLook)
}

// castLookIn picks a country's look from the setting's map (a bad or missing map, or a country
// it leaves out, falls back to the defaults).
func castLookIn(country, setting string) string {
	return countryValue(country, setting, defaultCastLook)
}

// byMarket is a per-market setting: the free-text key (tenant, then platform), else the tenant's
// country in the JSON map key, else the built-in defaults; "" when the country is unknown.
// Shared by the cast look and the voice accent (video_defaults.go).
func byMarket(ctx context.Context, db *ent.Client, tenantID uuid.UUID, key, byCountryKey string, defaults map[string]string) string {
	if v := strings.TrimSpace(svcconfig.Value(ctx, db, tenantID, key)); v != "" {
		return truncateRunes(v, 120)
	}
	return countryValue(tenantCountry(ctx, db, tenantID), svcconfig.Value(ctx, db, tenantID, byCountryKey), defaults)
}

// tenantCountry is the tenant's ISO country code, upper case; "" when unset.
func tenantCountry(ctx context.Context, db *ent.Client, tenantID uuid.UUID) string {
	if t, err := db.Tenant.Get(ctx, tenantID); err == nil && t.Country != nil {
		return strings.ToUpper(strings.TrimSpace(*t.Country))
	}
	return ""
}

// countryValue picks a country's value from a JSON map setting, else the defaults.
func countryValue(country, setting string, defaults map[string]string) string {
	if country == "" {
		return ""
	}
	var m map[string]string
	if raw := strings.TrimSpace(setting); raw != "" && json.Unmarshal([]byte(raw), &m) == nil {
		for k, v := range m {
			if strings.EqualFold(k, country) && strings.TrimSpace(v) != "" {
				return truncateRunes(strings.TrimSpace(v), 120)
			}
		}
	}
	return defaults[country]
}

func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}
