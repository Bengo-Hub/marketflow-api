package worker

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"time"

	entsql "entgo.io/ent/dialect/sql"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/encryption"
	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/connectedaccount"
	"github.com/bengobox/marketflow-api/internal/integrations/tiktok"
	"github.com/bengobox/marketflow-api/internal/modules/webhooks"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
)

// TikTokComments brings new comments on each connected TikTok business account's recent videos
// into the inbox (Phase 8 step 7). TikTok's comment webhook payload is not documented where we
// can read it, so this reads every 15 minutes instead: the account's newest videos (platform
// setting tiktok.comments.max_videos, default 10, only those from the last 30 days), and per
// video the newest comments back to the last read, at most tiktok.comments.max_pages pages of 30
// (default 1). The account's own comments and hidden ones are skipped.
//
// It does nothing until a tiktok_business account exists, which needs TikTok's Accounts API
// approval (requested 2026-12-10).
type TikTokComments struct {
	db     *ent.Client
	store  *webhooks.InboxStore
	logger *zap.Logger
	every  time.Duration
	now    func() time.Time
	// The TikTok calls are fields so tests use stubs.
	token    func(ctx context.Context, acc *ent.ConnectedAccount) (string, error)
	videos   func(ctx context.Context, token, businessID string, max int) ([]tiktok.AccountVideo, error)
	comments func(ctx context.Context, token, businessID, videoID, cursor string) ([]tiktok.AccountComment, string, error)
}

const (
	// KeyTikTokCommentVideos and KeyTikTokCommentPages bound one run per account.
	KeyTikTokCommentVideos = "tiktok.comments.max_videos"
	KeyTikTokCommentPages  = "tiktok.comments.max_pages"
	// ttPolledKey is the account metadata key holding the newest comment time already read.
	ttPolledKey = "tiktok_comments_polled_at"
	// ttVideoWindow is how far back a video still gets its comments read.
	ttVideoWindow = 30 * 24 * time.Hour
)

// NewTikTokComments builds the job.
func NewTikTokComments(db *ent.Client, keys *encryption.KeyProvider, logger *zap.Logger) *TikTokComments {
	tokens := tiktok.NewBusinessTokens(db, keys)
	return &TikTokComments{db: db, logger: logger.Named("tiktok-comments"),
		store: &webhooks.InboxStore{DB: db, Logger: logger.Named("tiktok-comments")}, every: 15 * time.Minute,
		now: time.Now, token: tokens.AccessToken, videos: tokens.Client.ListVideos, comments: tokens.Client.ListComments}
}

// Run reads every t.every until ctx ends; claim takes the period for one pod.
func (t *TikTokComments) Run(ctx context.Context, claim func(ctx context.Context, key string, ttl time.Duration) bool) {
	tk := time.NewTicker(t.every)
	defer tk.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tk.C:
			if claim == nil || claim(ctx, "marketflow:tiktok-comments", t.every) {
				if n := t.Tick(ctx); n > 0 {
					t.logger.Info("tiktok comments read", zap.Int("new", n))
				}
			}
		}
	}
}

func boundedSetting(ctx context.Context, db *ent.Client, key string, def, max int) int {
	if n, err := strconv.Atoi(strings.TrimSpace(svcconfig.Value(ctx, db, uuid.Nil, key))); err == nil && n >= 1 && n <= max {
		return n
	}
	return def
}

// Tick reads every active account once and returns how many new comments were stored.
func (t *TikTokComments) Tick(ctx context.Context) int {
	accs, err := t.db.ConnectedAccount.Query().Where(connectedaccount.AccountType(tiktok.AccountBusiness),
		connectedaccount.Status("active")).Limit(500).All(ctx)
	if err != nil {
		t.logger.Warn("tiktok business accounts not listed", zap.Error(err))
		return 0
	}
	if len(accs) == 0 {
		return 0
	}
	maxVideos := boundedSetting(ctx, t.db, KeyTikTokCommentVideos, 10, 20)
	pages := boundedSetting(ctx, t.db, KeyTikTokCommentPages, 1, 10)
	stored := 0
	for _, acc := range accs {
		if ctx.Err() != nil {
			break
		}
		stored += t.account(ctx, acc, maxVideos, pages)
	}
	return stored
}

// account reads one account's new comments, stores them and moves its read mark forward.
func (t *TikTokComments) account(ctx context.Context, acc *ent.ConnectedAccount, maxVideos, pages int) int {
	token, err := t.token(ctx, acc)
	if err != nil {
		t.logger.Info("tiktok account not read", zap.String("account", acc.ID.String()), zap.Error(err))
		return 0
	}
	now := t.now()
	var since time.Time
	if s, _ := acc.Metadata[ttPolledKey].(string); s != "" {
		since, _ = time.Parse(time.RFC3339, s)
	}
	if since.IsZero() {
		since = now.Add(-7 * 24 * time.Hour) // a first read looks back a week
	}
	videos, err := t.videos(ctx, token, acc.ExternalID, maxVideos)
	if err != nil {
		t.logger.Warn("tiktok videos not listed", zap.String("account", acc.ID.String()), zap.Error(err))
		return 0
	}
	newest := since
	var items []webhooks.InboxItem
	for _, v := range videos {
		if ctx.Err() != nil {
			break
		}
		if !v.CreatedAt.IsZero() && v.CreatedAt.Before(now.Add(-ttVideoWindow)) {
			continue
		}
		cursor := ""
		for i := 0; i < pages; i++ {
			list, next, err := t.comments(ctx, token, acc.ExternalID, v.ID, cursor)
			if err != nil {
				t.logger.Warn("tiktok comments not read", zap.String("account", acc.ID.String()), zap.String("video", v.ID), zap.Error(err))
				break
			}
			older := false
			for _, c := range list {
				if !c.CreatedAt.After(since) {
					older = true
					continue
				}
				if c.CreatedAt.After(newest) {
					newest = c.CreatedAt
				}
				if c.Owner || c.Hidden {
					continue
				}
				name := c.DisplayName
				if name == "" {
					name = c.Username
				}
				video := c.VideoID
				if video == "" {
					video = v.ID
				}
				items = append(items, webhooks.InboxItem{Platform: "tiktok", AccountID: acc.ExternalID, Kind: "comment",
					ExternalID: c.ID, PostID: video, SenderID: c.UserID, SenderName: name, Text: c.Text, At: c.CreatedAt})
			}
			if older || next == "" {
				break
			}
			cursor = next
		}
	}
	n := 0
	if len(items) > 0 {
		n = t.store.Store(ctx, items)
	}
	if newest.After(since) {
		// Merged into the stored metadata, so a token refreshed earlier in this run keeps its expiry.
		patch, _ := json.Marshal(map[string]string{ttPolledKey: newest.UTC().Format(time.RFC3339)})
		value := entsql.ExprFunc(func(b *entsql.Builder) {
			b.WriteString("(COALESCE(" + connectedaccount.FieldMetadata + ", '{}'::jsonb) || ")
			b.Arg(string(patch))
			b.WriteString("::jsonb)")
		})
		if err := t.db.ConnectedAccount.UpdateOneID(acc.ID).
			Modify(func(u *entsql.UpdateBuilder) { u.Set(connectedaccount.FieldMetadata, value) }).Exec(ctx); err != nil {
			t.logger.Warn("tiktok read mark not saved", zap.String("account", acc.ID.String()), zap.Error(err))
		}
	}
	return n
}
