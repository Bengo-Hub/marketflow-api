package learning

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	entsql "entgo.io/ent/dialect/sql"
	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/creativeversion"
)

// The proven hook (Meta dynamic creative, owner 2026-12-08): when one boost tests a video's hooks
// side by side as ad texts, the hook Meta's per-asset results crown is kept on the version as
// metadata.proven_hook. hookOf then names the version by it, so the learning loop's winners and
// best-hook lines speak of the hook people actually answered.

// ProvenHookKey is the version metadata key of the proven hook.
const ProvenHookKey = "proven_hook"

// ProvenHook is the winning hook of one dynamic boost with its lifetime numbers.
type ProvenHook struct {
	Hook        string    `json:"hook"`
	CampaignID  string    `json:"campaign_id"`
	Impressions int64     `json:"impressions"`
	Clicks      int64     `json:"clicks"`
	Results     int64     `json:"results"`
	Spend       float64   `json:"spend"`
	Currency    string    `json:"currency,omitempty"`
	At          time.Time `json:"at"`
}

// SaveProvenHook writes the proven hook on a version with one atomic jsonb merge.
func SaveProvenHook(ctx context.Context, db *ent.Client, tenantID, versionID uuid.UUID, p ProvenHook) error {
	entry, err := json.Marshal(map[string]any{ProvenHookKey: p})
	if err != nil {
		return err
	}
	col := creativeversion.FieldMetadata
	value := entsql.ExprFunc(func(b *entsql.Builder) {
		b.WriteString("(COALESCE(" + col + ", '{}'::jsonb) || ")
		b.Arg(string(entry))
		b.WriteString("::jsonb)")
	})
	_, err = db.CreativeVersion.Update().
		Where(creativeversion.ID(versionID), creativeversion.TenantID(tenantID)).
		Modify(func(u *entsql.UpdateBuilder) { u.Set(col, value) }).
		Save(ctx)
	return err
}

// ProvenHookOf reads a version's proven hook, "" when none.
func ProvenHookOf(meta map[string]any) string {
	m, _ := meta[ProvenHookKey].(map[string]any)
	h, _ := m["hook"].(string)
	return strings.TrimSpace(h)
}
