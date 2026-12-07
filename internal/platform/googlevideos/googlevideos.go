// Package googlevideos decides which YouTube videos a Google Performance Max asset group links
// (owner, 2026-12-06): always the videos already on the business's YouTube channel, as many as
// the setting allows. The number is configurable: the platform's service config, then the
// tenant's, then the campaign's own (connected account metadata), within Google's 15 a group and
// the plan's cap. Google makes no video for a group that has one of ours, so fewer of ours leaves
// it room only where the group has none.
package googlevideos

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/connectedaccount"
	"github.com/bengobox/marketflow-api/internal/integrations/google"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
)

// Limits and keys.
const (
	// GoogleMax is Google's limit of videos in one asset group.
	GoogleMax = 15
	// Key is the service config row (platform, then tenant): a number from 0 to 15.
	Key = "ads.google.video_limit"
	// MetaCampaignLimits is the connected Google Ads account's metadata map of campaign id to its
	// own number, which wins over the setting.
	MetaCampaignLimits = "google_campaign_video_limit"
)

// Sources of a limit, for the campaign page.
const (
	SourceDefault  = "default"
	SourceSetting  = "setting" // platform or tenant service config
	SourceCampaign = "campaign"
	SourcePlan     = "plan" // the plan's cap was lower
)

// Limit is the number of videos of ours one asset group of the campaign should link, and where
// the number came from. uploadsAllowed is the plan's video uploads feature: without it a group
// holds one video of ours at most. campaignID "" reads the setting only (a campaign being made).
func Limit(ctx context.Context, db *ent.Client, tenantID uuid.UUID, accountMeta map[string]any, campaignID string, uploadsAllowed bool) (int, string) {
	n, src := GoogleMax, SourceDefault
	if v, ok := parse(svcconfig.Value(ctx, db, tenantID, Key)); ok {
		n, src = v, SourceSetting
	}
	if campaignID != "" {
		if m, ok := accountMeta[MetaCampaignLimits].(map[string]any); ok {
			if v, ok := number(m[campaignID]); ok {
				n, src = v, SourceCampaign
			}
		}
	}
	if !uploadsAllowed && n > 1 {
		n, src = 1, SourcePlan
	}
	return n, src
}

// parse reads a setting value from 0 to GoogleMax.
func parse(s string) (int, bool) {
	v, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil || v < 0 || v > GoogleMax {
		return 0, false
	}
	return v, true
}

// number reads a JSON number from 0 to GoogleMax.
func number(v any) (int, bool) {
	switch x := v.(type) {
	case float64:
		if x >= 0 && x <= GoogleMax && x == float64(int(x)) {
			return int(x), true
		}
	case int:
		if x >= 0 && x <= GoogleMax {
			return x, true
		}
	}
	return 0, false
}

// ChannelVideos are the public and unlisted videos on the tenant's connected YouTube channel,
// newest first; nil without a channel or when YouTube does not answer (the caller keeps the
// videos MarketFlow posted). tokens renews the channel's access token.
func ChannelVideos(ctx context.Context, db *ent.Client, tokens AccessTokens, hc *http.Client, tenantID uuid.UUID) []string {
	if tokens == nil {
		return nil
	}
	yt, err := db.ConnectedAccount.Query().Where(connectedaccount.TenantIDEQ(tenantID), connectedaccount.AccountTypeEQ("youtube_channel"),
		connectedaccount.StatusEQ("active")).First(ctx)
	if err != nil || yt.ExternalID == "" {
		return nil
	}
	cctx, cancel := context.WithTimeout(ctx, readTimeout)
	defer cancel()
	tok, err := tokens.AccessToken(cctx, yt)
	if err != nil {
		return nil
	}
	ids, err := google.ChannelUploads(cctx, hc, google.YouTubeAPIBase, tok, yt.ExternalID, 50)
	if err != nil {
		return nil
	}
	return ids
}

// AccessTokens renews a connected account's access token (google.Tokens).
type AccessTokens interface {
	AccessToken(ctx context.Context, acc *ent.ConnectedAccount) (string, error)
}

// readTimeout bounds the channel read: the token renewal and two YouTube calls.
const readTimeout = 15 * time.Second

// Pick is the videos to link, up to limit: first the ones the caller names (the ad's own video),
// then the channel's, newest first, each once.
func Pick(limit int, first []string, channel ...[]string) []string {
	seen := map[string]bool{}
	var out []string
	add := func(list []string) {
		for _, id := range list {
			id = strings.TrimSpace(id)
			if id == "" || seen[id] || len(out) >= limit {
				continue
			}
			seen[id] = true
			out = append(out, id)
		}
	}
	add(first)
	for _, c := range channel {
		add(c)
	}
	return out
}
