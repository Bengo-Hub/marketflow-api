// Package metakeys writes single keys of a row's jsonb metadata column. Many jobs keep their notes
// on the same lead, campaign or connected account. One that reads the whole map, changes a key and
// writes the map back wipes what another job saved in between. Here Postgres merges the keys into
// the row as it is when the UPDATE runs: a second writer waits for the first and then works on the
// updated row (https://www.postgresql.org/docs/17/transaction-iso.html, Read Committed).
//
// It is a leaf package, so every module can use it. The functions return what Modify takes:
//
//	set, err := metakeys.Set(map[string]any{"ended_by": "owner", "error": nil})
//	db.Campaign.UpdateOneID(id).SetStatus("completed").Modify(set).Exec(ctx)
package metakeys

import (
	"encoding/json"
	"fmt"
	"slices"

	"entgo.io/ent/dialect/sql"
)

// Column is the column's name in every table that has one.
const Column = "metadata"

// Set puts the keys of patch into metadata and leaves every other key alone. A nil value removes
// its key.
func Set(patch map[string]any) (func(*sql.UpdateBuilder), error) {
	keep, drop, err := split(patch)
	if err != nil {
		return nil, err
	}
	return set(func(b *sql.Builder) { merged(b, current, keep, drop) }), nil
}

// SetIn does the same one level down, in the object under metadata[key], such as the notes of one
// ad platform on a campaign.
func SetIn(key string, patch map[string]any) (func(*sql.UpdateBuilder), error) {
	keep, drop, err := split(patch)
	if err != nil {
		return nil, err
	}
	inner := func(b *sql.Builder) {
		object(b, func(b *sql.Builder) {
			b.WriteString("(" + Column + " -> ")
			text(b, key)
			b.WriteString(")")
		})
	}
	return set(func(b *sql.Builder) {
		b.WriteString("(")
		current(b)
		b.WriteString(" || jsonb_build_object(")
		text(b, key)
		b.WriteString(", ")
		merged(b, inner, keep, drop)
		b.WriteString("))")
	}), nil
}

// Count adds n to the number under metadata[key]. A key that is missing or no number starts at 0.
func Count(key string, n int) func(*sql.UpdateBuilder) {
	return set(func(b *sql.Builder) {
		value := func() {
			b.WriteString(Column + " -> ")
			text(b, key)
		}
		b.WriteString("(")
		current(b)
		b.WriteString(" || jsonb_build_object(")
		text(b, key)
		b.WriteString(", (CASE WHEN jsonb_typeof(")
		value()
		b.WriteString(") = 'number' THEN (")
		value()
		b.WriteString(")::numeric ELSE 0 END) + ")
		b.Arg(n)
		b.WriteString("::int))")
	})
}

func set(expr func(*sql.Builder)) func(*sql.UpdateBuilder) {
	return func(u *sql.UpdateBuilder) { u.Set(Column, sql.ExprFunc(expr)) }
}

// split separates the keys to write, as JSON, from the keys to remove.
func split(patch map[string]any) (string, []string, error) {
	keep := make(map[string]any, len(patch))
	var drop []string
	for k, v := range patch {
		if v == nil {
			drop = append(drop, k)
			continue
		}
		keep[k] = v
	}
	slices.Sort(drop) // the same statement every time, so Postgres can reuse its plan
	raw, err := json.Marshal(keep)
	if err != nil {
		return "", nil, fmt.Errorf("encode metadata: %w", err)
	}
	return string(raw), drop, nil
}

// merged writes: base, with the keys of raw on top, without the keys of drop.
func merged(b *sql.Builder, base func(*sql.Builder), raw string, drop []string) {
	b.WriteString("((")
	base(b)
	b.WriteString(" || ")
	// ExprFunc with Arg numbers the placeholders. A "?" inside sql.Expr stays a "?" in a SET clause.
	b.Arg(raw)
	b.WriteString("::jsonb)")
	for _, k := range drop {
		b.WriteString(" - ")
		text(b, k)
	}
	b.WriteString(")")
}

func current(b *sql.Builder) {
	object(b, func(b *sql.Builder) { b.WriteString(Column) })
}

// object is value when it is a JSON object, else an empty one (SQL NULL, JSON null, a list).
func object(b *sql.Builder, value func(*sql.Builder)) {
	b.WriteString("(CASE WHEN jsonb_typeof(")
	value(b)
	b.WriteString(") = 'object' THEN ")
	value(b)
	b.WriteString(" ELSE '{}'::jsonb END)")
}

func text(b *sql.Builder, s string) {
	b.Arg(s)
	b.WriteString("::text")
}
