package integrations

import (
	"encoding/json"
	"net/http"
	"strings"

	eventslib "github.com/Bengo-Hub/shared-events"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/connectedaccount"
	"github.com/bengobox/marketflow-api/internal/httpapi"
	"github.com/bengobox/marketflow-api/internal/integrations/gbp"
	"github.com/bengobox/marketflow-api/internal/outbox"
)

// The Business Profile review event (gbp.ReviewReceivedTopic) replaced
// ordering.google_review.received, which nothing consumed.
const (
	GBPReviewAggregate     = gbp.ReviewAggregate
	GBPReviewReceivedEvent = gbp.ReviewReceivedEvent
	GBPReviewReceivedTopic = gbp.ReviewReceivedTopic
)

// GoogleBusinessPush receives Google's review notifications from the Pub/Sub push subscription.
// The OIDC token must be Google's, for the configured audience and push service account. Each
// connected tenant on the location gets one outbox event in one transaction; a failed write
// answers 500 so Pub/Sub delivers again on its own backoff. Anything else is acknowledged.
// @Summary Google Business Profile review push (Pub/Sub)
// @Tags Integrations
// @Accept json
// @Success 204
// @Failure 401 {object} httpapi.ErrorResponse
// @Router /integrations/google-business/pubsub [post]
func (h *Handler) GoogleBusinessPush(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	_, extra, err := gbp.LoadPlatformClient(ctx, h.db, h.keys)
	if err != nil || h.gbp.Push == nil {
		httpapi.Error(w, http.StatusServiceUnavailable, "not_configured", "review push is not set up", nil)
		return
	}
	bearer := strings.TrimSpace(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
	if err := h.gbp.Push.Verify(ctx, bearer, extra[gbp.KeyPubSubAudience], extra[gbp.KeyPubSubServiceAccount]); err != nil {
		h.logger.Warn("google review push refused", zap.Error(err))
		httpapi.Error(w, http.StatusUnauthorized, "unauthorized", "invalid push token", nil)
		return
	}
	var env gbp.PushEnvelope
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&env); err != nil {
		w.WriteHeader(http.StatusNoContent) // a body Pub/Sub cannot fix: acknowledge it
		return
	}
	n, err := gbp.DecodePushData(env.Message.Data)
	if err != nil || !n.IsReview() {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	location := strings.Trim(n.Location, "/")
	rows, err := h.db.ConnectedAccount.Query().Where(connectedaccount.AccountTypeEQ(gbp.AccountType),
		connectedaccount.ExternalIDEQ(location), connectedaccount.StatusEQ("active")).All(ctx)
	if err != nil {
		httpapi.Error(w, http.StatusInternalServerError, "query_failed", "connections not read", nil)
		return
	}
	if len(rows) == 0 {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	tx, err := h.db.Tx(ctx)
	if err != nil {
		httpapi.Error(w, http.StatusInternalServerError, "tx_failed", "try again", nil)
		return
	}
	for _, row := range rows {
		if err := outbox.Enqueue(ctx, tx.OutboxEvent, gbpReviewEvent(row, n, env.Message.MessageID)); err != nil {
			_ = tx.Rollback()
			h.logger.Error("google review event not written", zap.Error(err))
			httpapi.Error(w, http.StatusInternalServerError, "outbox_failed", "try again", nil)
			return
		}
	}
	if err := tx.Commit(); err != nil {
		httpapi.Error(w, http.StatusInternalServerError, "tx_failed", "try again", nil)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// gbpReviewEvent is one received review for one connection. The aggregate id is the connection
// row's id (a UUID, as the outbox poller needs).
func gbpReviewEvent(row *ent.ConnectedAccount, n gbp.Notification, messageID string) *eventslib.Event {
	return eventslib.NewEvent(GBPReviewReceivedEvent, GBPReviewAggregate, row.ID, row.TenantID, map[string]any{
		"connection_id":     row.ID.String(),
		"notification_type": n.Type,
		"review_name":       strings.Trim(n.Review, "/"),
		"location":          strings.Trim(n.Location, "/"),
		"location_name":     row.DisplayName,
		"pubsub_message_id": messageID,
	})
}
