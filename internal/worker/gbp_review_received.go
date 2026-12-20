package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/nats-io/nats.go/jetstream"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/integrations/gbp"
	"github.com/bengobox/marketflow-api/internal/modules/seo"
)

// GBPReviewReceivedHandler reads a tenant's reviews as soon as Google pushes a new or changed one
// (marketflow.gbp_review.received, written by the Pub/Sub push route). It runs the same sync as the
// daily job, so storing, drafting, auto replies and follow-ups behave the same. One sync per tenant
// per claim window: a push inside the window goes back with the registry's backoff (10 s, then a
// minute) and reads again once the window ends, so a burst of reviews costs a few syncs, not one
// each. The sync reads from the last synced time, so a repeat finds nothing new.
type GBPReviewReceivedHandler struct {
	db     *ent.Client
	sync   func(ctx context.Context, acc *ent.ConnectedAccount) (seo.SyncResult, error)
	claim  func(ctx context.Context, key string, ttl time.Duration) bool
	window time.Duration
	logger *zap.Logger
}

// errSyncBusy sends the message back for a later delivery while another sync of the tenant runs.
var errSyncBusy = errors.New("a review sync for this tenant ran within the last minute")

// Handler is the job's consumer for Google's review pushes.
func (j *GBPReviewsDaily) Handler() *GBPReviewReceivedHandler {
	return &GBPReviewReceivedHandler{db: j.db, sync: j.svc.SyncTenant, claim: j.claim, window: time.Minute,
		logger: j.logger.Named("push")}
}

func (*GBPReviewReceivedHandler) Subject() string { return gbp.ReviewReceivedTopic }
func (*GBPReviewReceivedHandler) Durable() string { return "marketflow-gbp-review-received" }

type gbpReviewReceived struct {
	TenantID     string `json:"tenant_id"`
	ConnectionID string `json:"connection_id"`
}

func (h *GBPReviewReceivedHandler) Handle(ctx context.Context, msg jetstream.Msg) error {
	var ev gbpReviewReceived
	if err := json.Unmarshal(eventBody(msg.Data()), &ev); err != nil {
		return dropPoison(h.logger, msg, "decode "+gbp.ReviewReceivedTopic, err)
	}
	tid, err := uuid.Parse(ev.TenantID)
	if err != nil {
		return dropPoison(h.logger, msg, "decode "+gbp.ReviewReceivedTopic, fmt.Errorf("tenant id: %w", err))
	}
	return h.run(ctx, tid)
}

// run syncs the tenant's connection; a gone or unlinked connection is nothing to do.
func (h *GBPReviewReceivedHandler) run(ctx context.Context, tid uuid.UUID) error {
	if h.db == nil || h.sync == nil {
		return nil
	}
	row, err := gbp.Row(ctx, h.db, tid)
	if err != nil {
		if ent.IsNotFound(err) {
			return nil
		}
		return err
	}
	if row == nil || row.Status != "active" || row.RefreshCiphertext == "" {
		return nil
	}
	if h.claim != nil && !h.claim(ctx, "mf:gbp-review-push:"+tid.String(), h.window) {
		return errSyncBusy
	}
	res, err := h.sync(ctx, row)
	switch {
	case errors.Is(err, seo.ErrWaitingGoogle):
		// Google has not granted the API; the daily job tries again, a retry here would not help.
		h.logger.Info("review push waits for Google access", zap.String("tenant", tid.String()))
		return nil
	case gbp.NotConnected(err):
		// The connection needs a reconnect or a location; the Presence card already says so.
		return nil
	case err != nil:
		return err
	}
	h.logger.Info("reviews read after a push", zap.String("tenant", tid.String()),
		zap.Int("new", res.New), zap.Int("drafted", res.Drafted), zap.Int("auto_sent", res.AutoSent),
		zap.Int("follow_ups", res.FollowUps))
	return nil
}
