package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	eventslib "github.com/Bengo-Hub/shared-events"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/modules/tenantmerge"
)

type fakeMergeSteps struct {
	err     error
	handled int
	failed  []string
}

func (f *fakeMergeSteps) Handle(context.Context, eventslib.TenantMergeRequest) (tenantmerge.Result, error) {
	f.handled++
	return tenantmerge.Result{}, f.err
}

func (f *fakeMergeSteps) Fail(_ context.Context, _ eventslib.TenantMergeRequest, reason string) error {
	f.failed = append(f.failed, reason)
	return nil
}

func mergeRequestMsg(t *testing.T, service string) fakeMsg {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"payload": map[string]any{
		"merge_id": uuid.New(), "source_tenant_id": uuid.New(), "target_tenant_id": uuid.New(),
		"hq_outlet_id": uuid.New(), "steps": []map[string]any{{"service": service}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	return fakeMsg{data: raw}
}

func TestTenantMergeHandler(t *testing.T) {
	h := NewTenantMergeHandler(nil, zap.NewNop())
	if h.Subject() != "auth.tenant.merge.requested" || (&Registry{cfg: &Config{}}).streamFor(h.Subject()) != "auth" {
		t.Fatalf("subject %s on stream %s", h.Subject(), (&Registry{cfg: &Config{}}).streamFor(h.Subject()))
	}

	refused := &fakeMergeSteps{err: fmt.Errorf("%w: 2 deals", tenantmerge.ErrCannotMerge)}
	h.steps = refused
	if err := h.Handle(context.Background(), mergeRequestMsg(t, tenantmerge.StepName)); err != nil {
		t.Fatalf("a refused merge is answered, not retried: %v", err)
	}
	if len(refused.failed) != 1 {
		t.Fatalf("failed answers %v", refused.failed)
	}

	busy := &fakeMergeSteps{err: errors.New("database busy")}
	h.steps = busy
	msg := mergeRequestMsg(t, tenantmerge.StepName)
	if err := h.Handle(context.Background(), msg); err == nil || len(busy.failed) != 0 {
		t.Fatalf("a transient error is retried: %v, answers %v", err, busy.failed)
	}
	h.OnFinalFailure(context.Background(), msg)
	if len(busy.failed) != 1 {
		t.Fatalf("the last delivery answers failed: %v", busy.failed)
	}

	other := &fakeMergeSteps{}
	h.steps = other
	h.OnFinalFailure(context.Background(), mergeRequestMsg(t, "treasury"))
	if len(other.failed) != 0 {
		t.Fatal("answered a step that is not ours")
	}
}
