package creative

import (
	"context"
	"testing"

	"github.com/google/uuid"
)

// The daily render cap is service_config creative.renders_daily; without a database (or a value)
// it is the documented fallback of 20.
func TestRendersDailyFallback(t *testing.T) {
	if got := RendersDaily(context.Background(), nil, uuid.New()); got != DefaultRendersDaily || DefaultRendersDaily != 20 {
		t.Fatalf("fallback: %d", got)
	}
}
