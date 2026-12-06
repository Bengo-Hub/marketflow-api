package knowledge

import (
	entsql "entgo.io/ent/dialect/sql"
	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent/knowledgebaseentry"
	"github.com/bengobox/marketflow-api/internal/ent/predicate"
)

// OwnOfferings matches what a business sells by its own knowledge entries. Every reader that asks
// "what does this tenant offer" uses it, because tenant_id alone is not enough: the platform tenant
// owns all shared (scope platform) rows, so without the scope check it appeared to sell the Forever
// products. Entries whose item is no longer sold (stale) and suggestions are left out as well.
func OwnOfferings(tenantID uuid.UUID) predicate.KnowledgeBaseEntry {
	return knowledgebaseentry.And(
		knowledgebaseentry.TenantID(tenantID),
		knowledgebaseentry.ScopeNEQ("platform"),
		knowledgebaseentry.CategoryIn("product", "service", "course", "menu"),
		notSuggested(),
		func(sel *entsql.Selector) {
			sel.Where(entsql.ExprP("COALESCE(" + sel.C(knowledgebaseentry.FieldMetadata) + "->>'" + metaStale + "', '') <> 'true'"))
		},
	)
}
