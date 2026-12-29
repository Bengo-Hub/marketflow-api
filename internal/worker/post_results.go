package worker

import (
	"context"
	"time"

	entsql "entgo.io/ent/dialect/sql"
	"entgo.io/ent/dialect/sql/sqljson"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/creativeasset"
	"github.com/bengobox/marketflow-api/internal/ent/creativeversion"
	"github.com/bengobox/marketflow-api/internal/ent/publishjob"
	"github.com/bengobox/marketflow-api/internal/modules/learning"
	"github.com/bengobox/marketflow-api/internal/modules/publishing"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
)

// PostResults reads what each published post got (views, likes, comments, shares) once a day while
// it is young, so the business's own posts help decide which research plays work. One pod at a time
// takes a tick; a post that cannot be read waits longer each time, and after its window it is left
// alone, so a deleted post or a closed connection never costs calls for ever.
type PostResults struct {
	db *ent.Client
	// account is the job's connected account with a working token (publishing.EntStore.Account).
	account func(ctx context.Context, tenantID, accountID string) (publishing.Account, error)
	readers map[string]publishing.FigureReader
	logger  *zap.Logger
	now     func() time.Time
}

// Service config keys (platform).
const (
	// KeyPostResultsDays is how long after posting a post is still read (default 30, 7 to 90).
	KeyPostResultsDays = "posts.results.days"
	// KeyPostResultsMax is the most posts one tick reads (default 300, 10 to 2000).
	KeyPostResultsMax = "posts.results.max"
)

const (
	postResultsTick  = 6 * time.Hour
	postResultsAgain = 20 * time.Hour
	// postResultsPause is left between two reads, so a tick never bursts on a platform.
	postResultsPause = 200 * time.Millisecond
)

// NewPostResults builds the job; readers are the adapters that can read figures.
func NewPostResults(db *ent.Client, account func(ctx context.Context, tenantID, accountID string) (publishing.Account, error), logger *zap.Logger, readers ...publishing.FigureReader) *PostResults {
	p := &PostResults{db: db, account: account, readers: map[string]publishing.FigureReader{}, logger: logger.Named("post-results"), now: time.Now}
	for _, r := range readers {
		p.readers[r.Platform()] = r
	}
	return p
}

// Run reads every 6 hours until ctx ends; claim takes the period for one pod.
func (p *PostResults) Run(ctx context.Context, claim func(ctx context.Context, key string, ttl time.Duration) bool) {
	t := time.NewTicker(postResultsTick)
	defer t.Stop()
	for {
		if claim == nil || claim(ctx, "marketflow:post-results", postResultsTick-time.Minute) {
			if read, failed := p.Tick(ctx); read+failed > 0 {
				p.logger.Info("post results read", zap.Int("posts", read), zap.Int("failed", failed))
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Tick reads the posts that are due, newest first.
func (p *PostResults) Tick(ctx context.Context) (read, failed int) {
	platforms := make([]string, 0, len(p.readers))
	for k := range p.readers {
		platforms = append(platforms, k)
	}
	now := p.now().UTC()
	days := svcconfig.Int(ctx, p.db, uuid.Nil, KeyPostResultsDays, 30, 7, 90)
	jobs, err := p.db.PublishJob.Query().
		Where(publishjob.StatusEQ(publishing.StatusPublished), publishjob.PlatformIn(platforms...),
			publishjob.PublishedAtGTE(now.AddDate(0, 0, -days)), publishjob.PublishedAtLT(now.Add(-postResultsAgain)),
			publishjob.ExternalIDNEQ(""),
			func(s *entsql.Selector) {
				next := sqljson.Path(learning.PostResultsNextKey)
				s.Where(entsql.Or(
					entsql.Not(sqljson.HasKey(publishjob.FieldMetadata, next)),
					sqljson.ValueLTE(publishjob.FieldMetadata, now.Format(time.RFC3339), next)))
			}).
		Order(ent.Desc(publishjob.FieldPublishedAt)).
		Limit(svcconfig.Int(ctx, p.db, uuid.Nil, KeyPostResultsMax, 300, 10, 2000)).All(ctx)
	if err != nil {
		p.logger.Warn("posts not listed", zap.Error(err))
		return 0, 0
	}
	if len(jobs) == 0 {
		return 0, 0
	}
	versions, err := p.versions(ctx, jobs)
	if err != nil {
		p.logger.Warn("the posts' videos not loaded", zap.Error(err))
		return 0, 0
	}
	type opened struct {
		acct publishing.Account
		err  error
	}
	accounts := map[uuid.UUID]opened{}
	for _, j := range jobs {
		if ctx.Err() != nil {
			return read, failed
		}
		a, ok := accounts[j.ConnectedAccountID]
		if !ok {
			a.acct, a.err = p.account(ctx, j.TenantID.String(), j.ConnectedAccountID.String())
			accounts[j.ConnectedAccountID] = a
		}
		f, err := learning.PostFigures{}, a.err
		if err == nil {
			f, err = p.readers[j.Platform].Figures(ctx, a.acct, j.ExternalID)
		}
		if ctx.Err() != nil {
			return read, failed // a restart, not the platform
		}
		old := learning.FiguresOf(j.Metadata)
		next := now.Add(postResultsAgain)
		if err != nil {
			failed++
			old.Tries++
			f, next = old, now.Add(postResultsWait(old.Tries))
			p.logger.Info("post figures not read", zap.String("job", j.ID.String()), zap.String("platform", j.Platform),
				zap.Int("try", old.Tries), zap.Time("next", next), zap.Error(err))
		} else {
			read++
			f.At, f.Play, f.MadeAt = now, old.Play, old.MadeAt
		}
		if v := versions[j.AssetID]; v != nil && v.TenantID == j.TenantID {
			f.Play, f.MadeAt = learning.PlayOf(v.Metadata), v.CreatedAt.UTC()
		}
		if err := learning.SavePostFigures(ctx, p.db, j.ID, f, next); err != nil {
			p.logger.Warn("post figures not saved", zap.String("job", j.ID.String()), zap.Error(err))
		}
		select {
		case <-ctx.Done():
			return read, failed
		case <-time.After(postResultsPause):
		}
	}
	return read, failed
}

// postResultsWait is the wait after the n-th failed read: a day, doubling.
func postResultsWait(n int) time.Duration {
	return 24 * time.Hour << min(max(n, 1)-1, 6)
}

// versions finds the video or poster behind each post, by asset. One that was deleted is missing;
// the post then keeps the play it was read with before.
func (p *PostResults) versions(ctx context.Context, jobs []*ent.PublishJob) (map[uuid.UUID]*ent.CreativeVersion, error) {
	assetIDs := make([]uuid.UUID, 0, len(jobs))
	for _, j := range jobs {
		assetIDs = append(assetIDs, j.AssetID)
	}
	assets, err := p.db.CreativeAsset.Query().Where(creativeasset.IDIn(assetIDs...)).
		Select(creativeasset.FieldID, creativeasset.FieldVersionID).All(ctx)
	if err != nil {
		return nil, err
	}
	ids := make([]uuid.UUID, 0, len(assets))
	for _, a := range assets {
		ids = append(ids, a.VersionID)
	}
	rows, err := p.db.CreativeVersion.Query().Where(creativeversion.IDIn(ids...)).All(ctx)
	if err != nil {
		return nil, err
	}
	byID := make(map[uuid.UUID]*ent.CreativeVersion, len(rows))
	for _, v := range rows {
		byID[v.ID] = v
	}
	out := make(map[uuid.UUID]*ent.CreativeVersion, len(assets))
	for _, a := range assets {
		out[a.ID] = byID[a.VersionID]
	}
	return out, nil
}
