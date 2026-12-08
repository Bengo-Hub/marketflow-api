package worker

import (
	"context"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/funnel"
	enttenant "github.com/bengobox/marketflow-api/internal/ent/tenant"
	"github.com/bengobox/marketflow-api/internal/integrations/indexnow"
	"github.com/bengobox/marketflow-api/internal/modules/seo"
	tenantmod "github.com/bengobox/marketflow-api/internal/modules/tenant"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
)

// IndexNowDaily pings IndexNow once a day with the public pages (/p/ profiles and /f/ funnels) that
// are new or changed since the last day, on MarketFlow's own host. A URL is sent at most once a
// day: the run is claimed per UTC day and each URL per day as well, so a second pod or a restart
// never sends it twice. No key in service config (seo.indexnow_key) means nothing is sent.
type IndexNowDaily struct {
	db        *ent.Client
	claim     func(ctx context.Context, key string, ttl time.Duration) bool
	logger    *zap.Logger
	portalURL string
	client    indexnow.Client
	nowFn     func() time.Time
	every     time.Duration
}

// indexNowLookback is how far back a change counts: a day plus the check interval's slack.
const indexNowLookback = 30 * time.Hour

// NewIndexNowDaily builds the job; it checks every 6 hours and runs once per UTC day.
func NewIndexNowDaily(db *ent.Client, claim func(ctx context.Context, key string, ttl time.Duration) bool, portalURL string, logger *zap.Logger) *IndexNowDaily {
	return &IndexNowDaily{db: db, claim: claim, logger: logger.Named("indexnow"), portalURL: strings.TrimSuffix(portalURL, "/"),
		nowFn: time.Now, every: 6 * time.Hour}
}

// Run checks every few hours until ctx ends.
func (j *IndexNowDaily) Run(ctx context.Context) {
	t := time.NewTicker(j.every)
	defer t.Stop()
	for {
		j.tick(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (j *IndexNowDaily) tick(ctx context.Context) {
	key := strings.TrimSpace(svcconfig.Value(ctx, j.db, uuid.Nil, seo.KeyIndexNow))
	if !indexnow.ValidKey(key) || j.portalURL == "" {
		return
	}
	day := j.nowFn().UTC().Format("2006-01-02")
	if j.claim != nil && !j.claim(ctx, "mf:indexnow:"+day, 26*time.Hour) {
		return
	}
	urls, err := j.changed(ctx, j.nowFn().Add(-indexNowLookback))
	if err != nil {
		j.logger.Warn("changed pages not read", zap.Error(err))
		return
	}
	send := make([]string, 0, len(urls))
	for _, u := range urls {
		if j.claim == nil || j.claim(ctx, "mf:indexnow:"+day+":"+u, 26*time.Hour) {
			send = append(send, u)
		}
	}
	c := j.client
	c.Key = key
	if err := c.Submit(ctx, j.portalURL, send); err != nil {
		j.logger.Warn("IndexNow not told; next try tomorrow", zap.Int("urls", len(send)), zap.Error(err))
		return
	}
	if len(send) > 0 {
		j.logger.Info("IndexNow told", zap.Int("urls", len(send)))
	}
}

// changed lists the public pages changed since: published funnels of active businesses and the
// public profiles the sitemap lists (the same rules as the sitemap routes).
func (j *IndexNowDaily) changed(ctx context.Context, since time.Time) ([]string, error) {
	fs, err := j.db.Funnel.Query().Where(funnel.StatusEQ("published"), funnel.SlugNEQ(""), funnel.UpdatedAtGTE(since),
		funnel.HasTenantWith(enttenant.StatusEQ("active"))).Limit(indexnow.MaxURLs).Select(funnel.FieldSlug).All(ctx)
	if err != nil {
		return nil, err
	}
	ts, err := j.db.Tenant.Query().Where(enttenant.StatusEQ("active"), enttenant.BusinessTypeEQ(tenantmod.BusinessTypeFLP),
		enttenant.SlugNEQ(""), enttenant.UpdatedAtGTE(since)).Limit(indexnow.MaxURLs).Select(enttenant.FieldSlug).All(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(fs)+len(ts))
	for _, t := range ts {
		out = append(out, j.portalURL+"/p/"+url.PathEscape(t.Slug))
	}
	for _, f := range fs {
		out = append(out, j.portalURL+"/f/"+url.PathEscape(f.Slug))
	}
	if len(out) > indexnow.MaxURLs {
		out = out[:indexnow.MaxURLs]
	}
	return out, nil
}
