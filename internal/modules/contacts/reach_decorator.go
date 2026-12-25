package contacts

import (
	"context"
	"net/url"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
)

// ReachDecoration is what a reach decorator makes of one page: the rows to return (in order),
// fields to add to each, and top-level fields of the response (a filter's confirmation flag).
type ReachDecoration struct {
	Keep  []*ent.Contact
	Extra map[uuid.UUID]map[string]any
	Flags map[string]any
}

// ReachDecorator narrows or enriches a reach page for a query it owns (the customer Year in
// Review keeps only contacts with a recap for recap_year and adds their link). It returns nil
// when the query is not its own, and the page goes out unchanged. Paging is unaffected: the next
// cursor comes from the page before it was narrowed.
type ReachDecorator func(ctx context.Context, tenantID uuid.UUID, q url.Values, rows []*ent.Contact) (*ReachDecoration, error)

// WithReachDecorator adds a decorator to the S2S reach endpoint.
func WithReachDecorator(d ReachDecorator) func(*Handler) {
	return func(h *Handler) { h.reachDecorator = d }
}
