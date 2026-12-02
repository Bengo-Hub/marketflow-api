package marketingos

import (
	"context"
	"strings"

	entsql "entgo.io/ent/dialect/sql"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/tenant"
	"github.com/bengobox/marketflow-api/internal/flp"
	"github.com/bengobox/marketflow-api/internal/platform/shareddefaults"
)

// Bounds of the Forever brand fixup: one page of tenants at a time, and a hard stop well above
// any real tenant count so a bad cursor can never loop.
const (
	fixupPage     = 100
	fixupMaxPages = 500
)

// withoutForeverCopies is a Forever tenant's stored brand context with every value equal to the
// shared brief (or the old onboarding copy of the bio and featured products) emptied, and whether
// anything changed. Running it twice changes nothing the second time.
func withoutForeverCopies(t *ent.Tenant) (map[string]any, bool) {
	stored, ok := t.Metadata[MetadataKey].(map[string]any)
	if !ok || !shareddefaults.IsFLP(t) {
		return nil, false
	}
	out := make(map[string]any, len(stored))
	for k, v := range stored {
		out[k] = v
	}
	return out, len(shareddefaults.StripBrand(t, out)) > 0
}

// CleanForeverBrandCopies removes, for every Forever tenant, the brand context values onboarding
// once copied from the Forever defaults, so the tenant follows the shared brief from now on. It
// runs at deploy, walks the tenants in pages and logs each one it changes. Safe to run again.
func CleanForeverBrandCopies(ctx context.Context, db *ent.Client, logger *zap.Logger) (int, error) {
	changed := 0
	var after uuid.UUID
	for page := 0; page < fixupMaxPages; page++ {
		q := db.Tenant.Query().
			Where(func(s *entsql.Selector) {
				s.Where(entsql.ExprP("lower(" + s.C(tenant.FieldBusinessType) + ") = '" + strings.ToLower(flp.BusinessType) + "'"))
			}).
			Order(ent.Asc(tenant.FieldID)).Limit(fixupPage)
		if after != uuid.Nil {
			q = q.Where(tenant.IDGT(after))
		}
		rows, err := q.All(ctx)
		if err != nil {
			return changed, err
		}
		for _, t := range rows {
			clean, dirty := withoutForeverCopies(t)
			if !dirty {
				continue
			}
			s := &Service{db: db, logger: logger}
			if err := s.setKeys(ctx, t.ID, map[string]any{MetadataKey: clean}); err != nil {
				logger.Warn("forever brand fixup", zap.String("tenant", t.ID.String()), zap.Error(err))
				continue
			}
			changed++
			logger.Info("forever brand fixup: copied defaults removed", zap.String("tenant", t.ID.String()), zap.String("slug", t.Slug))
		}
		if len(rows) < fixupPage {
			return changed, nil
		}
		after = rows[len(rows)-1].ID
	}
	return changed, nil
}
