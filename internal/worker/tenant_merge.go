package worker

import (
	"context"
	"errors"
	"time"

	eventslib "github.com/Bengo-Hub/shared-events"
	"github.com/nats-io/nats.go/jetstream"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/modules/tenantmerge"
)

// tenantMergeTimeout bounds one attempt, inside the consumer's ack wait.
const tenantMergeTimeout = 90 * time.Second

// tenantMergeSteps is the merge step the handler drives (tenantmerge.Service).
type tenantMergeSteps interface {
	Handle(ctx context.Context, req eventslib.TenantMergeRequest) (tenantmerge.Result, error)
	Fail(ctx context.Context, req eventslib.TenantMergeRequest, reason string) error
}

// TenantMergeHandler runs marketflow's step of auth.tenant.merge.requested. A reason the owner
// must act on is answered as failed at once; any other error is retried by the registry and, on
// the last delivery, answered as failed so auth shows the step to retry.
type TenantMergeHandler struct {
	steps  tenantMergeSteps
	logger *zap.Logger
}

func NewTenantMergeHandler(steps tenantMergeSteps, logger *zap.Logger) *TenantMergeHandler {
	return &TenantMergeHandler{steps: steps, logger: logger.Named("tenant-merge")}
}

func (h *TenantMergeHandler) Subject() string { return eventslib.TenantMergeRequestedSubject }
func (h *TenantMergeHandler) Durable() string { return "marketflow-tenant-merge" }

func (h *TenantMergeHandler) Handle(ctx context.Context, msg jetstream.Msg) error {
	req, err := eventslib.ParseTenantMergeRequest(msg.Data())
	if err != nil {
		return dropPoison(h.logger, msg, "unreadable tenant merge request", err)
	}
	ctx, cancel := context.WithTimeout(ctx, tenantMergeTimeout)
	defer cancel()
	res, err := h.steps.Handle(ctx, req)
	if errors.Is(err, tenantmerge.ErrCannotMerge) {
		h.logger.Warn("tenant merge refused", zap.String("merge_id", req.MergeID.String()), zap.Error(err))
		return h.steps.Fail(ctx, req, err.Error())
	}
	if err != nil {
		return err
	}
	if !res.Skipped {
		h.logger.Info("tenant merge step done", zap.String("merge_id", req.MergeID.String()),
			zap.String("source", req.SourceSlug), zap.String("target", req.TargetSlug),
			zap.Int("rows", res.Rows), zap.Int("folded", res.Folded), zap.Bool("already", res.Already))
	}
	return nil
}

// OnFinalFailure answers failed after the last delivery, so the step does not sit unanswered.
func (h *TenantMergeHandler) OnFinalFailure(ctx context.Context, msg jetstream.Msg) {
	req, err := eventslib.ParseTenantMergeRequest(msg.Data())
	if err != nil {
		return
	}
	if _, asked := req.StepFor(tenantmerge.StepName); !asked {
		return
	}
	if err := h.steps.Fail(ctx, req, "marketflow could not finish its part after five tries; see the marketflow worker log"); err != nil {
		h.logger.Error("tenant merge: failed answer not queued", zap.String("merge_id", req.MergeID.String()), zap.Error(err))
	}
}
