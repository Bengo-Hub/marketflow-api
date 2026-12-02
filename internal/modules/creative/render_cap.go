package creative

import (
	"context"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
)

// KeyRendersDaily is service_config creative.renders_daily: paid poster renders a tenant may start
// a UTC day (platform row, tenant override), between 1 and MaxRendersDaily. Text-only revisions
// are free and not counted. Unset or out of range is DefaultRendersDaily.
const (
	KeyRendersDaily     = "creative.renders_daily"
	DefaultRendersDaily = 20
	MaxRendersDaily     = 1000
)

// RendersDaily is the tenant's daily render cap.
func RendersDaily(ctx context.Context, db *ent.Client, tenantID uuid.UUID) int {
	if db == nil {
		return DefaultRendersDaily
	}
	n, err := strconv.Atoi(strings.TrimSpace(svcconfig.Value(ctx, db, tenantID, KeyRendersDaily)))
	if err != nil || n < 1 || n > MaxRendersDaily {
		return DefaultRendersDaily
	}
	return n
}
