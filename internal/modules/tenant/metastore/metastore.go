// Package metastore writes tenant metadata keys atomically. It is a leaf package (ent and
// uuid only) so every module that owns a metadata key (tenant profile, marketingos brand
// context and switches, onboarding) can use it without import cycles.
package metastore

import (
	"context"
	"encoding/json"
	"fmt"

	"entgo.io/ent/dialect/sql"
	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
	enttenant "github.com/bengobox/marketflow-api/internal/ent/tenant"
)

// SetKeys merges values into a tenant's metadata in one UPDATE (metadata || patch), so
// concurrent writers of different keys never overwrite each other the way a
// read-modify-write of the whole map does. A key set to nil is removed. db may be a
// transaction's client (tx.Client()).
func SetKeys(ctx context.Context, db *ent.Client, tenantID uuid.UUID, values map[string]any) error {
	if len(values) == 0 {
		return nil
	}
	set := make(map[string]any, len(values))
	var drop []string
	for k, v := range values {
		if v == nil {
			drop = append(drop, k)
			continue
		}
		set[k] = v
	}
	patch, err := json.Marshal(set)
	if err != nil {
		return fmt.Errorf("encode metadata: %w", err)
	}
	// ExprFunc with b.Arg so the builder numbers the placeholders ($1, $2...); a "?" inside
	// sql.Expr is not rewritten in an UPDATE's SET clause.
	value := sql.ExprFunc(func(b *sql.Builder) {
		b.WriteString("((COALESCE(" + enttenant.FieldMetadata + ", '{}'::jsonb) || ")
		b.Arg(string(patch))
		b.WriteString("::jsonb)")
		for _, k := range drop {
			b.WriteString(" - ")
			b.Arg(k)
		}
		b.WriteString(")")
	})
	n, err := db.Tenant.Update().
		Where(enttenant.ID(tenantID)).
		Modify(func(u *sql.UpdateBuilder) {
			u.Set(enttenant.FieldMetadata, value)
		}).
		Save(ctx)
	if err != nil {
		return fmt.Errorf("update tenant metadata: %w", err)
	}
	if n == 0 {
		return fmt.Errorf("tenant not found")
	}
	return nil
}

// FillEmptyIn sets entries of the object under metadata[key] (such as "socials") only where the
// entry is missing or blank, in one UPDATE, so a value the business typed, even one saved a
// moment ago by another writer, is never overwritten. Empty values in fill are ignored.
func FillEmptyIn(ctx context.Context, db *ent.Client, tenantID uuid.UUID, key string, fill map[string]string) error {
	set := make(map[string]string, len(fill))
	for k, v := range fill {
		if v != "" {
			set[k] = v
		}
	}
	if key == "" || len(set) == 0 {
		return nil
	}
	patch, err := json.Marshal(set)
	if err != nil {
		return fmt.Errorf("encode metadata: %w", err)
	}
	col := enttenant.FieldMetadata
	// cur is the current object (an empty one when missing or not an object). The result is
	// cur, then the fill on top, then cur's non-blank entries back on top of the fill.
	cur := func(b *sql.Builder) {
		b.WriteString("(CASE WHEN jsonb_typeof(" + col + " -> ")
		b.Arg(key)
		b.WriteString(") = 'object' THEN " + col + " -> ")
		b.Arg(key)
		b.WriteString(" ELSE '{}'::jsonb END)")
	}
	value := sql.ExprFunc(func(b *sql.Builder) {
		b.WriteString("(COALESCE(" + col + ", '{}'::jsonb) || jsonb_build_object(")
		b.Arg(key)
		b.WriteString("::text, ")
		cur(b)
		b.WriteString(" || ")
		b.Arg(string(patch))
		b.WriteString("::jsonb || COALESCE((SELECT jsonb_object_agg(e.key, e.value) FROM jsonb_each(")
		cur(b)
		b.WriteString(") AS e WHERE btrim(e.value #>> '{}') <> ''), '{}'::jsonb)))")
	})
	n, err := db.Tenant.Update().
		Where(enttenant.ID(tenantID)).
		Modify(func(u *sql.UpdateBuilder) {
			u.Set(col, value)
		}).
		Save(ctx)
	if err != nil {
		return fmt.Errorf("update tenant metadata: %w", err)
	}
	if n == 0 {
		return fmt.Errorf("tenant not found")
	}
	return nil
}
