package marketingos

import (
	"cmp"
	"context"
	"encoding/json"
	"slices"

	"entgo.io/ent/dialect/sql"
	"entgo.io/ent/dialect/sql/sqljson"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/tenant"
)

// One set of daily ideas serves every Forever distributor (todayprompts), so its plays come from
// all of them together. A play id is a shape in fixed labels, the same for everybody. Only the
// shape and how many businesses won or lost with it are used, never a business's own figures.

// maxSharedBusinesses bounds the businesses one shared set reads.
const maxSharedBusinesses = 500

// SharedPlays are the plays for ideas that every business of a type gets, best first.
func SharedPlays(ctx context.Context, db *ent.Client, businessType string) ([]PlaySignal, error) {
	var rows []struct {
		Plays string `json:"plays"`
	}
	err := db.Tenant.Query().
		Where(tenant.BusinessType(businessType), func(s *sql.Selector) {
			s.Where(sqljson.HasKey(tenant.FieldMetadata, sqljson.Path(PlaysKey)))
		}).
		Order(ent.Desc(tenant.FieldUpdatedAt), ent.Asc(tenant.FieldID)).Limit(maxSharedBusinesses).
		Modify(func(s *sql.Selector) {
			s.Select().AppendSelectExprAs(sql.Expr(s.C(tenant.FieldMetadata)+"->>'"+PlaysKey+"'"), "plays")
		}).Scan(ctx, &rows)
	if err != nil {
		return nil, err
	}
	lists := make([][]Play, 0, len(rows))
	for _, r := range rows {
		var list []Play
		if json.Unmarshal([]byte(r.Plays), &list) == nil {
			lists = append(lists, list)
		}
	}
	return sharedPlays(lists), nil
}

// sharedPlays ranks the plays of several businesses: by how many more won with a play than lost
// with it, then by how strong the market shows it. One that lost more often than it won is out.
func sharedPlays(lists [][]Play) []PlaySignal {
	type tally struct {
		play             Play
		won, lost, using int
	}
	by := map[string]*tally{}
	for _, list := range lists {
		for _, p := range list {
			t := by[p.ID]
			if t == nil {
				t = &tally{play: p}
				by[p.ID] = t
			}
			switch {
			case p.Status == PlayWon:
				t.won++
			case p.Status == PlayLost:
				t.lost++
			}
			if p.Open() {
				t.using++
			}
			if p.Score > t.play.Score {
				t.play = p
			}
		}
	}
	var ranked []*tally
	for _, id := range sortedKeys(by) {
		if t := by[id]; t.using > 0 && t.lost <= t.won && t.play.Better != "" {
			ranked = append(ranked, t)
		}
	}
	slices.SortStableFunc(ranked, func(a, b *tally) int {
		return cmp.Or(cmp.Compare(b.won-b.lost, a.won-a.lost), cmp.Compare(b.play.Score, a.play.Score))
	})
	out := make([]PlaySignal, 0, maxPlaySignals)
	for _, t := range ranked[:min(len(ranked), maxPlaySignals)] {
		out = append(out, PlaySignal{ID: t.play.ID, Text: t.play.words(), Won: t.won > t.lost})
	}
	return out
}

// ClosedPlay reports whether the business gave this play up: its owner turned it off, or it lost.
func ClosedPlay(meta map[string]any, id string) bool {
	return id != "" && slices.ContainsFunc(ReadPlays(meta), func(p Play) bool {
		return p.ID == id && (p.ByOwner || p.Status == PlayLost)
	})
}
