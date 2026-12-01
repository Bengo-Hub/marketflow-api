package creative

import (
	"context"
	"net/url"
	"strings"
	"time"

	"entgo.io/ent/dialect/sql"
	"entgo.io/ent/dialect/sql/sqljson"
	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/creativebrief"
	"github.com/bengobox/marketflow-api/internal/ent/predicate"
)

// BriefFilter narrows the Studio list (owner, 2026-12-01: an All tab, advanced filters and
// pagination). Every field is optional.
type BriefFilter struct {
	// Status is active (default), archived or all.
	Status string
	// Q matches words in the ad's title or its product's name, any case.
	Q string
	// Objective and Language are exact values (the brief's goal and language).
	Objective string
	Language  string
	// Source is promotion, catalogue or typed: where the ad's product came from.
	Source string
	// From and To bound the last update, as YYYY-MM-DD days (To includes its whole day).
	From, To string
}

// BriefFilterFrom reads the filter from the list's query string.
func BriefFilterFrom(q url.Values) BriefFilter {
	g := func(k string) string { return strings.TrimSpace(q.Get(k)) }
	return BriefFilter{Status: g("status"), Q: g("q"), Objective: g("objective"), Language: g("language"),
		Source: g("source"), From: g("from"), To: g("to")}
}

func (f BriefFilter) predicates(tenantID uuid.UUID) []predicate.CreativeBrief {
	where := []predicate.CreativeBrief{creativebrief.TenantID(tenantID)}
	switch f.Status {
	case "all":
	case "archived":
		where = append(where, creativebrief.Status("archived"))
	default:
		where = append(where, creativebrief.Status("active"))
	}
	if f.Q != "" {
		q := f.Q
		where = append(where, creativebrief.Or(
			creativebrief.TitleContainsFold(q),
			func(s *sql.Selector) {
				// The product's name inside the offering JSON, any case; % and _ typed by the
				// person are literal.
				pat := "%" + likeEscaper.Replace(strings.ToLower(q)) + "%"
				s.Where(sql.P(func(b *sql.Builder) {
					b.WriteString("LOWER(" + s.C(creativebrief.FieldOffering) + "->>'name') LIKE ").Arg(pat).WriteString(` ESCAPE '\'`)
				}))
			},
		))
	}
	if f.Objective != "" {
		where = append(where, creativebrief.Objective(f.Objective))
	}
	if f.Language != "" {
		where = append(where, creativebrief.Language(f.Language))
	}
	switch f.Source {
	case "promotion":
		where = append(where, func(s *sql.Selector) {
			s.Where(sqljson.ValueEQ(creativebrief.FieldOffering, "PROMOTION", sqljson.Path("type")))
		})
	case "catalogue":
		where = append(where, func(s *sql.Selector) {
			s.Where(sql.And(notPromotion(s), sqljson.HasKey(creativebrief.FieldOffering, sqljson.Path("source_id"))))
		})
	case "typed":
		where = append(where, func(s *sql.Selector) {
			s.Where(sql.And(notPromotion(s), sql.Not(sqljson.HasKey(creativebrief.FieldOffering, sqljson.Path("source_id")))))
		})
	}
	if t, err := time.Parse("2006-01-02", f.From); err == nil {
		where = append(where, creativebrief.UpdatedAtGTE(t))
	}
	if t, err := time.Parse("2006-01-02", f.To); err == nil {
		where = append(where, creativebrief.UpdatedAtLT(t.AddDate(0, 0, 1)))
	}
	return where
}

// ListBriefsFiltered pages a tenant's briefs by the filter, newest first (served by the
// tenant_id, status, created_at index for the usual tabs).
func (s *Service) ListBriefsFiltered(ctx context.Context, tenantID uuid.UUID, f BriefFilter, limit, offset int) ([]*ent.CreativeBrief, int, error) {
	q := s.db.CreativeBrief.Query().Where(f.predicates(tenantID)...)
	total, err := q.Clone().Count(ctx)
	if err != nil {
		return nil, 0, err
	}
	rows, err := q.Order(ent.Desc(creativebrief.FieldCreatedAt), ent.Desc(creativebrief.FieldID)).Limit(limit).Offset(offset).All(ctx)
	return rows, total, err
}

// likeEscaper makes a LIKE pattern match the typed text literally.
var likeEscaper = strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)

// notPromotion is an offering that is not a promotion, including one with no type at all (a plain
// NOT on the JSON comparison is NULL, so false, when the key is missing).
func notPromotion(s *sql.Selector) *sql.Predicate {
	return sql.P(func(b *sql.Builder) {
		b.WriteString("COALESCE(" + s.C(creativebrief.FieldOffering) + "->>'type', '') <> 'PROMOTION'")
	})
}
