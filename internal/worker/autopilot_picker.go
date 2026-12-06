package worker

import (
	"context"
	"sync"

	"github.com/google/uuid"
)

// AutopilotPicker is the Studio's picture picker as the worker's autopilot runs use it
// (creative.AssetFinder.Preselected): the same ranking and preselection the owner sees in the
// Studio, never a second picker. The runners are built before the object storage and the picker's
// sources, so the picker is bound with Set once it exists; until then a run keeps the old defaults.
type AutopilotPicker struct {
	mu   sync.RWMutex
	pick func(ctx context.Context, tenantID, briefID uuid.UUID) (photos, clips []string)
}

// Set binds the Studio picker.
func (p *AutopilotPicker) Set(pick func(ctx context.Context, tenantID, briefID uuid.UUID) (photos, clips []string)) {
	p.mu.Lock()
	p.pick = pick
	p.mu.Unlock()
}

// Pick is what the picker would tick for a brief; nothing before Set.
func (p *AutopilotPicker) Pick(ctx context.Context, tenantID, briefID uuid.UUID) (photos, clips []string) {
	if p == nil {
		return nil, nil
	}
	p.mu.RLock()
	pick := p.pick
	p.mu.RUnlock()
	if pick == nil {
		return nil, nil
	}
	return pick(ctx, tenantID, briefID)
}

// WithAssetPicker makes the runner's videos start from the Studio picker's choice.
func (r *AutopilotRunner) WithAssetPicker(pick func(ctx context.Context, tenantID, briefID uuid.UUID) (photos, clips []string)) *AutopilotRunner {
	r.creative = r.creative.WithAssetPicker(pick)
	return r
}
