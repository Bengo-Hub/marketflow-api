package creative

import (
	"context"

	entsql "entgo.io/ent/dialect/sql"
	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/creativeasset"
	"github.com/bengobox/marketflow-api/internal/ent/publishjob"
)

// The after-use check (after_use.go) runs when a post finishes. A video that was still in use
// then (a boost or Run ads campaign launching, running or paused) is checked again here, every
// hour, so its file goes once that campaign ends (owner 2026-11-30).

// WithAfterUse lets the hourly purge re-check posted videos (SweepPosted).
func (p *Purger) WithAfterUse(u *AfterUse) *Purger {
	p.afterUse = u
	return p
}

// SweepPosted runs the after-use check on approved videos that still hold their file, have no
// countdown yet and have at least one finished post. Bounded per pass; oldest posts first.
func (p *Purger) SweepPosted(ctx context.Context) (int, error) {
	if p.afterUse == nil {
		return 0, nil
	}
	ids, err := p.db.PublishJob.Query().
		Where(publishjob.StatusIn("published", "failed", "cancelled"),
			func(s *entsql.Selector) {
				t := entsql.Table(creativeasset.Table)
				s.Where(entsql.In(s.C(publishjob.FieldAssetID),
					entsql.Select(t.C(creativeasset.FieldID)).From(t).
						Where(entsql.And(entsql.IsNull(t.C(creativeasset.FieldPurgedAt)), entsql.IsNull(t.C(creativeasset.FieldExpiresAt))))))
			}).
		Order(ent.Asc(publishjob.FieldUpdatedAt)).
		Limit(purgeBatch).
		Select(publishjob.FieldAssetID).
		Strings(ctx)
	if err != nil {
		return 0, err
	}
	seen := map[string]bool{}
	checked := 0
	for _, raw := range ids {
		if seen[raw] {
			continue
		}
		seen[raw] = true
		id, err := uuid.Parse(raw)
		if err != nil {
			continue
		}
		if err := p.afterUse.Check(ctx, id); err != nil {
			return checked, err
		}
		checked++
	}
	return checked, nil
}
