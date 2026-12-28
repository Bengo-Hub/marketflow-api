package creative

import (
	"context"
	"encoding/json"

	entsql "entgo.io/ent/dialect/sql"
	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/creativeversion"
)

// addVersionMeta adds keys to a version's metadata in one statement and leaves the other keys as
// they are now. Several readers of one version finish at the same time (the ad text, the interests,
// a poster's reading), so writing back a whole copy would drop what another one just kept.
func addVersionMeta(ctx context.Context, db *ent.Client, tenantID, versionID uuid.UUID, patch map[string]any) error {
	b, err := json.Marshal(patch)
	if err != nil {
		return err
	}
	return db.CreativeVersion.Update().Where(creativeversion.ID(versionID), creativeversion.TenantID(tenantID)).
		Modify(func(u *entsql.UpdateBuilder) {
			u.Set(creativeversion.FieldMetadata, entsql.ExprFunc(func(x *entsql.Builder) {
				x.WriteString("(COALESCE(" + creativeversion.FieldMetadata + ", '{}'::jsonb) || ")
				x.Arg(string(b))
				x.WriteString("::jsonb)")
			}))
		}).Exec(ctx)
}
