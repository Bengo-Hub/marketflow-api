package worker

import (
	"context"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/connectedaccount"
	"github.com/bengobox/marketflow-api/internal/encryption"
)

// pageSubscriber subscribes a Facebook Page to the app's webhook fields (meta.Client).
type pageSubscriber interface {
	SubscribePageLeads(ctx context.Context, pageToken, pageID string) error
}

// PageSubscriptions keeps every connected Facebook Page subscribed to the app's webhook fields
// (meta.PageWebhookFields: leadgen, feed, messages, messaging_postbacks), so leads, comments and
// Messenger reach MarketFlow for every tenant, not only those who ran a lead boost (Phase 8 step 1,
// 2026-12-08). A Page that already has every field costs two reads. The outcome is kept on the
// account's metadata (page_webhooks, page_webhooks_error, page_webhooks_at) for the setup list.
type PageSubscriptions struct {
	db     *ent.Client
	keys   *encryption.KeyProvider
	meta   pageSubscriber
	logger *zap.Logger
	every  time.Duration
	batch  int
	// decrypt reads a Page token; a field so tests need no key provider.
	decrypt func(ctx context.Context, ciphertext string) (string, error)
}

// NewPageSubscriptions builds the job: on start, then every 6 hours.
func NewPageSubscriptions(db *ent.Client, keys *encryption.KeyProvider, m pageSubscriber, logger *zap.Logger) *PageSubscriptions {
	p := &PageSubscriptions{db: db, keys: keys, meta: m, logger: logger.Named("page-subscriptions"), every: 6 * time.Hour, batch: 100}
	p.decrypt = func(ctx context.Context, c string) (string, error) { return keys.Decrypt(ctx, c) }
	return p
}

// Run checks once a minute after start, then every p.every; claim takes the period for one pod.
func (p *PageSubscriptions) Run(ctx context.Context, claim func(ctx context.Context, key string, ttl time.Duration) bool) {
	first := time.NewTimer(time.Minute)
	defer first.Stop()
	t := time.NewTicker(p.every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-first.C:
		case <-t.C:
		}
		if claim == nil || claim(ctx, "marketflow:page-subscriptions", p.every) {
			n, failed := p.Tick(ctx)
			p.logger.Info("page subscriptions checked", zap.Int("pages", n), zap.Int("failed", failed))
		}
	}
}

// Tick checks every active Facebook Page account, keyset paged. It returns the pages checked and
// how many Meta refused. One refusal never stops the rest.
func (p *PageSubscriptions) Tick(ctx context.Context) (checked, failed int) {
	var after uuid.UUID
	for {
		q := p.db.ConnectedAccount.Query().Where(
			connectedaccount.Platform("meta"),
			connectedaccount.AccountType("facebook_page"),
			connectedaccount.Status("active"),
			connectedaccount.TokenCiphertextNEQ(""),
		).Order(ent.Asc(connectedaccount.FieldID)).Limit(p.batch)
		if after != uuid.Nil {
			q = q.Where(connectedaccount.IDGT(after))
		}
		rows, err := q.All(ctx)
		if err != nil {
			p.logger.Warn("page subscriptions: list accounts", zap.Error(err))
			return checked, failed
		}
		for _, acc := range rows {
			after = acc.ID
			if ctx.Err() != nil {
				return checked, failed
			}
			checked++
			if !p.one(ctx, acc) {
				failed++
			}
		}
		if len(rows) < p.batch {
			return checked, failed
		}
	}
}

// one subscribes one Page and records the outcome on the account.
func (p *PageSubscriptions) one(ctx context.Context, acc *ent.ConnectedAccount) bool {
	md := map[string]any{}
	for k, v := range acc.Metadata {
		md[k] = v
	}
	md["page_webhooks_at"] = time.Now().UTC().Format(time.RFC3339)
	ok := true
	tok, err := p.decrypt(ctx, acc.TokenCiphertext)
	if err == nil {
		err = p.meta.SubscribePageLeads(ctx, tok, acc.ExternalID)
	}
	if err != nil {
		ok = false
		md["page_webhooks"] = "failed"
		md["page_webhooks_error"] = err.Error()
		p.logger.Warn("page not subscribed", zap.String("account", acc.ID.String()), zap.Error(err))
	} else {
		md["page_webhooks"] = "on"
		delete(md, "page_webhooks_error")
	}
	if err := p.db.ConnectedAccount.UpdateOneID(acc.ID).SetMetadata(md).Exec(ctx); err != nil {
		p.logger.Warn("page subscription outcome not saved", zap.String("account", acc.ID.String()), zap.Error(err))
	}
	return ok
}
