// Package publishing posts approved creative videos to tenants' own social accounts (Sprint 16).
//
// One Adapter per platform behind one port, so the job runner, the resume logic, preflight and
// the calendar never branch on the platform. Platform contracts were checked against the
// official docs on 2026-11-03: docs/integrations/organic-publishing-apis.md (marketflow docs).
//
// Every platform is off until its approval lands (owner rule, 2026-11-03: build first, switch on
// later): Meta App Review (pages_manage_posts, instagram_content_publish), Google OAuth
// verification (youtube.upload) and the TikTok video.publish audit. The switches are the
// platform ProviderSetting publishing/<platform> enabled flag, read through Enabled.
package publishing

import (
	"context"
	"errors"
	"time"
)

// Platforms.
const (
	Facebook  = "facebook"
	Instagram = "instagram"
	YouTube   = "youtube"
	TikTok    = "tiktok"
)

// ChunkSize is the upload chunk: 8 MiB, a multiple of 256 KiB (YouTube's rule) and inside
// TikTok's 5 to 64 MB range. One chunk is held in memory at a time.
const ChunkSize = 8 << 20

// Video describes the file to post, read from the approved creative asset.
type Video struct {
	URL        string // public object-storage URL (Facebook and Instagram pull it with file_url)
	Bytes      int64
	DurationMS int
	Width      int
	Height     int
	FPS        float64
}

// MediaPhoto marks a post of an approved poster (a still picture) instead of a video (owner,
// 2026-12-03: a poster, or a marketing team post pictured in the Studio, posts like a video).
// Facebook Pages and Instagram take it; YouTube and TikTok take videos only.
const MediaPhoto = "photo"

// Post is what one job publishes.
type Post struct {
	// Media is "" for a video and MediaPhoto for a picture (job metadata "media"); a photo's file
	// is the Video's URL, width and height.
	Media   string
	Caption string
	// AIGenerated sets every platform's AI label: is_ai_generated (Facebook, Instagram),
	// containsSyntheticMedia (YouTube), is_aigc (TikTok). Creative Studio videos always set it.
	AIGenerated bool
	// MadeForKids is YouTube's selfDeclaredMadeForKids, always sent explicitly.
	MadeForKids bool
	// DisableComments turns comments off for this post. Comments are on by default on every
	// platform (owner, 2026-11-29); the person can untick "Allow comments" in the post dialog.
	// Stored on the job's metadata as allow_comments; a job without it keeps comments on.
	// Instagram turns them off after publishing (comment_enabled=false), TikTok sends
	// disable_comment when the TikTok choices are missing. YouTube's own made-for-kids rule turns
	// them off on kids videos; Facebook Reels take no comment switch in the API.
	DisableComments bool
	// TikTok holds what the person chose in the publish dialog for a TikTok post. TikTok's
	// posting guidelines require the privacy level and the interaction switches to be the
	// person's own choice, so nil (a job from before this field) falls back to the defaults.
	TikTok *TikTokOptions
	// YouTube holds the playlists the person picked or named for a YouTube post (job metadata
	// "youtube", youtube_playlists.go); nil adds the video to none.
	YouTube *YouTubeOptions
}

// TikTokOptions is the post_info the person chose for a TikTok post (stored on the job's
// metadata under "tiktok").
type TikTokOptions struct {
	PrivacyLevel string `json:"privacy_level"`
	AllowComment bool   `json:"allow_comment"`
	AllowDuet    bool   `json:"allow_duet"`
	AllowStitch  bool   `json:"allow_stitch"`
	// BrandOrganic: the video promotes the business's own brand ("Your brand").
	BrandOrganic bool `json:"brand_organic"`
	// BrandContent: a paid partnership promoting a third party ("Branded content"). TikTok does
	// not allow it with the SELF_ONLY privacy level.
	BrandContent bool `json:"brand_content"`
}

// UploadState is the resumable position, stored in PublishJob.metadata after every
// acknowledged chunk.
type UploadState struct {
	SessionURI string `json:"session_uri,omitempty"` // YouTube session, rupload URL, TikTok upload_url
	ExternalID string `json:"external_id,omitempty"` // video_id, container id or publish_id
	Offset     int64  `json:"offset"`
	ChunkIndex int    `json:"chunk_index"`
	// VideoAssetID is the reshaped copy being posted instead of the job's asset (a 9:16
	// rendition of a landscape ad), so a resumed upload keeps sending the same file.
	VideoAssetID string `json:"video_asset_id,omitempty"`
	// ReframeWaits and ReframeSince bound the wait for that copy (runner.go reframeWait): each
	// wait is longer, and the post fails once ReframeMaxWait has passed since the first.
	ReframeWaits int        `json:"reframe_waits,omitempty"`
	ReframeSince *time.Time `json:"reframe_since,omitempty"`
	// YouTube playlists after the upload: the ones tried (never sent twice), the new playlist made
	// (once), and what YouTube refused, for the post's detail.
	Playlists        []string `json:"playlists,omitempty"`
	NewPlaylistID    string   `json:"new_playlist_id,omitempty"`
	NewPlaylistTried bool     `json:"new_playlist_tried,omitempty"`
	PlaylistErrors   []string `json:"playlist_errors,omitempty"`
	// Inbox marks a TikTok video sent to the person's inbox instead of posted directly; InboxSince
	// is when TikTok delivered it there, so the post waits for the person (tiktok_inbox.go).
	Inbox      bool       `json:"inbox,omitempty"`
	InboxSince *time.Time `json:"inbox_since,omitempty"`
}

// Result is a platform's answer to a status check.
type Result struct {
	Done       bool // published or failed for good
	Published  bool
	Waiting    bool // the platform has the video and waits for the person to post it (TikTok inbox)
	ExternalID string
	Permalink  string
	Error      string
}

// Adapter is one platform's publishing protocol.
type Adapter interface {
	Platform() string
	// Start opens the upload (a session, a container, an init) and returns the first state.
	Start(ctx context.Context, acct Account, v Video, p Post) (UploadState, error)
	// Upload sends from st.Offset and returns the new state; a platform that pulls the file by
	// URL returns the final state at once.
	Upload(ctx context.Context, acct Account, v Video, st UploadState) (UploadState, error)
	// Finish publishes the uploaded video (Facebook finish, Instagram media_publish).
	Finish(ctx context.Context, acct Account, p Post, st UploadState) (UploadState, error)
	// Status reports processing on the platform after Finish.
	Status(ctx context.Context, acct Account, st UploadState) (Result, error)
}

// PhotoPoster is an adapter that can post a still picture in one go (Facebook /photos, an
// Instagram image container). The picture is pulled by Meta from its public URL.
type PhotoPoster interface {
	PostPhoto(ctx context.Context, acct Account, v Video, p Post) (Result, error)
}

// Account is the connected account a job posts to, with a decrypted token.
type Account struct {
	ID         string
	ExternalID string // Page id, IG user id, YouTube channel, TikTok open_id
	// TenantID is set for a Business Profile reference row: ordering's routes are by tenant.
	TenantID string
	Token    string
	Scopes   []string
}

// ErrDisabled means the platform's switch is off (its approval has not landed).
var ErrDisabled = errors.New("publishing to this platform is not switched on yet")
