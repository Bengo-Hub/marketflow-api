package worker

import (
	"context"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/encryption"
	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/connectedaccount"
	"github.com/bengobox/marketflow-api/internal/integrations/google"
	"github.com/bengobox/marketflow-api/internal/modules/inbox"
	"github.com/bengobox/marketflow-api/internal/modules/webhooks"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
)

// YouTubeComments brings new comments on each connected YouTube channel's videos into the inbox
// (Phase 8 step 5, owner 2026-12-08). YouTube has no comment webhooks, so it reads every 30
// minutes, newest first, back to the last read, within a page budget per channel (platform
// setting youtube.comments.max_pages, default 2 pages of 50, 1 quota unit each). The items go
// through the same store as Meta's, so tagging, the automatic answer and replies work the same;
// the channel's own comments are skipped.
type YouTubeComments struct {
	db     *ent.Client
	tokens *google.Tokens
	store  *webhooks.InboxStore
	logger *zap.Logger
	every  time.Duration
	// read is inbox.YouTubeComments; a field so tests use a stub.
	read func(ctx context.Context, token, channelID, page string) ([]inbox.YouTubeComment, string, error)
	// token is the channel's access token; a field so tests need no Google.
	token func(ctx context.Context, acc *ent.ConnectedAccount) (string, error)
}

// KeyYouTubeCommentPages is the platform setting for the pages read per channel a run.
const KeyYouTubeCommentPages = "youtube.comments.max_pages"

// ytPolledKey is the account metadata key holding the newest comment time already read.
const ytPolledKey = "youtube_comments_polled_at"

// NewYouTubeComments builds the job.
func NewYouTubeComments(db *ent.Client, keys *encryption.KeyProvider, logger *zap.Logger) *YouTubeComments {
	y := &YouTubeComments{db: db, tokens: google.NewTokens(db, keys), logger: logger.Named("youtube-comments"),
		store: &webhooks.InboxStore{DB: db, Logger: logger.Named("youtube-comments")}, every: 30 * time.Minute,
		read: inbox.YouTubeComments}
	y.token = y.tokens.AccessToken
	return y
}

// Run reads every y.every until ctx ends; claim takes the period for one pod.
func (y *YouTubeComments) Run(ctx context.Context, claim func(ctx context.Context, key string, ttl time.Duration) bool) {
	t := time.NewTicker(y.every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if claim == nil || claim(ctx, "marketflow:youtube-comments", y.every) {
				n := y.Tick(ctx)
				y.logger.Info("youtube comments read", zap.Int("new", n))
			}
		}
	}
}

// Tick reads every active channel once and returns how many new comments were stored.
func (y *YouTubeComments) Tick(ctx context.Context) int {
	pages := 2
	if n, err := strconv.Atoi(strings.TrimSpace(svcconfig.Value(ctx, y.db, uuid.Nil, KeyYouTubeCommentPages))); err == nil && n >= 1 && n <= 20 {
		pages = n
	}
	accs, err := y.db.ConnectedAccount.Query().Where(connectedaccount.AccountType("youtube_channel"),
		connectedaccount.Status("active")).Limit(500).All(ctx)
	if err != nil {
		y.logger.Warn("youtube channels not listed", zap.Error(err))
		return 0
	}
	stored := 0
	for _, acc := range accs {
		if ctx.Err() != nil {
			break
		}
		stored += y.channel(ctx, acc, pages)
	}
	return stored
}

// channel reads one channel's new comments, stores them and moves its read mark forward.
func (y *YouTubeComments) channel(ctx context.Context, acc *ent.ConnectedAccount, pages int) int {
	token, err := y.token(ctx, acc)
	if err != nil {
		y.logger.Info("youtube channel not read", zap.String("account", acc.ID.String()), zap.Error(err))
		return 0
	}
	var since time.Time
	if s, _ := acc.Metadata[ytPolledKey].(string); s != "" {
		since, _ = time.Parse(time.RFC3339, s)
	} else {
		since = time.Now().Add(-7 * 24 * time.Hour) // a first read looks back a week
	}
	newest := since
	var items []webhooks.InboxItem
	page := ""
	for i := 0; i < pages; i++ {
		list, next, err := y.read(ctx, token, acc.ExternalID, page)
		if err != nil {
			y.logger.Warn("youtube comments not read", zap.String("account", acc.ID.String()), zap.Error(err))
			break
		}
		older := false
		for _, c := range list {
			if !c.At.After(since) {
				older = true
				continue
			}
			if c.At.After(newest) {
				newest = c.At
			}
			if c.AuthorChannelID == acc.ExternalID {
				continue // the channel's own comment
			}
			items = append(items, webhooks.InboxItem{Platform: "youtube", AccountID: acc.ExternalID, Kind: "comment",
				ExternalID: c.ID, PostID: c.VideoID, SenderID: c.AuthorChannelID, SenderName: c.AuthorName, Text: c.Text, At: c.At})
		}
		if older || next == "" {
			break
		}
		page = next
	}
	n := 0
	if len(items) > 0 {
		n = y.store.Store(ctx, items)
	}
	if newest.After(since) {
		md := map[string]any{}
		for k, v := range acc.Metadata {
			md[k] = v
		}
		md[ytPolledKey] = newest.UTC().Format(time.RFC3339)
		if err := y.db.ConnectedAccount.UpdateOneID(acc.ID).SetMetadata(md).Exec(ctx); err != nil {
			y.logger.Warn("youtube read mark not saved", zap.String("account", acc.ID.String()), zap.Error(err))
		}
	}
	return n
}
