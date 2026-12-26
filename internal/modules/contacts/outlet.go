package contacts

import (
	"context"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/platform/outletview"
)

// OutletHoldsUntagged reports whether outlet's view takes contacts that name no outlet.
func (s *Service) OutletHoldsUntagged(ctx context.Context, tenantID uuid.UUID, outlet string) bool {
	return outletview.IncludesUntagged(ctx, s.client, tenantID, outlet)
}
