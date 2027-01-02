package publishing

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
)

// TikTokDirect posts to the creator's account with the Content Posting API (Direct Post):
//  1. POST /v2/post/publish/creator_info/query/ for the allowed privacy levels, the interaction
//     switches and the longest video the creator may post;
//  2. POST /v2/post/publish/video/init/ with post_info (is_aigc set) and source_info, either
//     PULL_FROM_URL (the media domain must be verified in the TikTok developer portal) or
//     FILE_UPLOAD, which returns an upload_url;
//  3. FILE_UPLOAD only: PUT each chunk with Content-Range (206 means more, 201 means done);
//  4. POST /v2/post/publish/status/fetch/ until PUBLISH_COMPLETE or FAILED.
//
// A post TikTok refuses because it has not audited the app goes to the person's TikTok inbox instead
// (tiktok_inbox.go).
type TikTokDirect struct {
	API     string // https://open.tiktokapis.com
	Privacy string // the privacy_level of a post without the person's choices
	Pull    bool   // PULL_FROM_URL instead of FILE_UPLOAD, for videos under PullPrefix
	// PullPrefix is the URL prefix verified in the TikTok developer portal. A video outside it
	// (a provider-hosted link) goes as FILE_UPLOAD, because TikTok refuses to pull from an
	// unverified prefix with url_ownership_unverified.
	PullPrefix string
	HTTP       *http.Client
	// Learned hears what TikTok answered about the audit: false for a post it refused as unaudited,
	// true for a public post it took (WithAudited keeps it). nil skips it.
	Learned func(ctx context.Context, passed bool)
	// DefaultPrivacy is the privacy level for a post without the person's choices
	// (publishing.tiktok.default_privacy); "" or nil keeps Privacy.
	DefaultPrivacy func(ctx context.Context) string
}

// DefaultTikTokPullPrefix is MarketFlow's public media prefix, the one to verify with TikTok.
const DefaultTikTokPullPrefix = "https://media.codevertexafrica.com/marketflow/"

func NewTikTokDirect(api, privacy string, pull bool) *TikTokDirect {
	if privacy == "" {
		privacy = "SELF_ONLY"
	}
	return &TikTokDirect{API: strings.TrimSuffix(api, "/"), Privacy: privacy, Pull: pull,
		PullPrefix: DefaultTikTokPullPrefix, HTTP: noRedirectClient(5 * time.Minute)}
}

// WithPullPrefix replaces the verified prefix (MF_PUBLISHING_TIKTOK_PULL_PREFIX); "" keeps it.
func (t *TikTokDirect) WithPullPrefix(prefix string) *TikTokDirect {
	if prefix = strings.TrimSpace(prefix); prefix != "" {
		t.PullPrefix = prefix
	}
	return t
}

// canPull says whether TikTok may pull this video itself: pulling is on and the URL is an
// https URL under the verified prefix, compared after parsing so "..", a different host or a
// look-alike host such as media.codevertexafrica.com.evil.example never matches.
func (t *TikTokDirect) canPull(videoURL string) bool {
	if !t.Pull || t.PullPrefix == "" || videoURL == "" {
		return false
	}
	u, err := url.Parse(videoURL)
	p, perr := url.Parse(t.PullPrefix)
	if err != nil || perr != nil || u.Scheme != "https" || p.Scheme != "https" {
		return false
	}
	if !strings.EqualFold(u.Host, p.Host) || u.User != nil || strings.Contains(u.Path, "..") {
		return false
	}
	return strings.HasPrefix(u.Path, p.Path)
}

func (*TikTokDirect) Platform() string { return TikTok }

// TikTok chunk rules: at least 5 MB and at most 64 MB a chunk, the last one may carry the
// remainder (up to 128 MB), and a file under 5 MB goes as one chunk.
const tiktokMinChunk = 5 * 1000 * 1000

// tiktokMaxSingle is the largest file sent as one chunk (TikTok's chunk maximum).
const tiktokMaxSingle = 64 * 1000 * 1000

// tiktokBigChunk is the chunk size of a file over tiktokMaxSingle.
const tiktokBigChunk = 10 * 1000 * 1000

// tiktokChunks gives the chunk size and count for a file. A file up to 64 MB goes as one chunk
// whose chunk_size is the whole file: a 9.7 MB video declared as one 8 MiB chunk was refused with
// "The chunk size is invalid" (2026-11-30). A larger file goes in 10 MB chunks, the remainder
// riding on the last one (at most 20 MB, under TikTok's 128 MB last-chunk limit).
func tiktokChunks(size int64) (chunk int64, count int) {
	if size <= tiktokMaxSingle {
		return size, 1
	}
	return tiktokBigChunk, int(size / tiktokBigChunk)
}

type tiktokCreator struct {
	CreatorAvatarURL        string   `json:"creator_avatar_url"`
	CreatorUsername         string   `json:"creator_username"`
	CreatorNickname         string   `json:"creator_nickname"`
	PrivacyLevelOptions     []string `json:"privacy_level_options"`
	CommentDisabled         bool     `json:"comment_disabled"`
	DuetDisabled            bool     `json:"duet_disabled"`
	StitchDisabled          bool     `json:"stitch_disabled"`
	MaxVideoPostDurationSec int      `json:"max_video_post_duration_sec"`
}

// CreatorInfo is what the publish dialog shows for a TikTok account: who will post, the privacy
// levels the creator may choose, the interactions the creator turned off in TikTok, and the
// longest video allowed.
type CreatorInfo struct {
	Nickname        string   `json:"nickname"`
	Username        string   `json:"username"`
	AvatarURL       string   `json:"avatar_url"`
	PrivacyLevels   []string `json:"privacy_level_options"`
	CommentDisabled bool     `json:"comment_disabled"`
	DuetDisabled    bool     `json:"duet_disabled"`
	StitchDisabled  bool     `json:"stitch_disabled"`
	MaxVideoSeconds int      `json:"max_video_post_duration_sec"`
	// Unaudited is set while TikTok has not audited MarketFlow: the video goes to the TikTok inbox,
	// Note says so.
	Unaudited bool   `json:"unaudited,omitempty"`
	Note      string `json:"note,omitempty"`
}

// CreatorInfo calls creator_info/query for the account.
func (t *TikTokDirect) CreatorInfo(ctx context.Context, a Account) (CreatorInfo, error) {
	var ci tiktokCreator
	if err := t.call(ctx, a, "/v2/post/publish/creator_info/query/", map[string]any{}, &ci); err != nil {
		return CreatorInfo{}, fmt.Errorf("tiktok creator info: %w", err)
	}
	return CreatorInfo{Nickname: ci.CreatorNickname, Username: ci.CreatorUsername, AvatarURL: ci.CreatorAvatarURL,
		PrivacyLevels: ci.PrivacyLevelOptions, CommentDisabled: ci.CommentDisabled, DuetDisabled: ci.DuetDisabled,
		StitchDisabled: ci.StitchDisabled, MaxVideoSeconds: ci.MaxVideoPostDurationSec}, nil
}

func (t *TikTokDirect) Start(ctx context.Context, a Account, v Video, p Post) (UploadState, error) {
	var ci tiktokCreator
	if err := t.call(ctx, a, "/v2/post/publish/creator_info/query/", map[string]any{}, &ci); err != nil {
		if needsInbox(err) {
			return t.startInbox(ctx, a, v)
		}
		return UploadState{}, fmt.Errorf("tiktok creator info: %w", err)
	}
	fallback := t.Privacy
	if t.DefaultPrivacy != nil {
		if v := t.DefaultPrivacy(ctx); v != "" {
			fallback = v
		}
	}
	postInfo, err := tiktokPostInfo(ci, p, fallback)
	if err != nil {
		return UploadState{}, err
	}
	if ci.MaxVideoPostDurationSec > 0 && v.DurationMS > ci.MaxVideoPostDurationSec*1000 {
		return UploadState{}, fmt.Errorf("this TikTok account can post videos up to %d seconds", ci.MaxVideoPostDurationSec)
	}
	// The direct way is tried on every post, so nothing has to be switched once TikTok's audit passes.
	st, err := t.open(ctx, a, v, tiktokDirectPath, postInfo)
	if needsInbox(err) {
		if strings.Contains(err.Error(), TikTokUnauditedCode) {
			t.learned(ctx, false)
		}
		return t.startInbox(ctx, a, v)
	}
	if err == nil && postInfo["privacy_level"] == "PUBLIC_TO_EVERYONE" {
		t.learned(ctx, true) // an unaudited app never gets a public post through
	}
	return st, err
}

// learned reports what TikTok answered about the audit.
func (t *TikTokDirect) learned(ctx context.Context, passed bool) {
	if t.Learned != nil {
		t.Learned(ctx, passed)
	}
}

// open starts an upload on path: a direct post with its post_info, or a video for the inbox, which
// takes none.
func (t *TikTokDirect) open(ctx context.Context, a Account, v Video, path string, postInfo map[string]any) (UploadState, error) {
	pull := t.canPull(v.URL)
	out, err := t.initPost(ctx, a, v, path, postInfo, pull)
	if err != nil && pull && strings.Contains(err.Error(), "url_ownership_unverified") {
		// The prefix is not verified (yet) in the developer portal: send the bytes instead.
		pull = false
		out, err = t.initPost(ctx, a, v, path, postInfo, false)
	}
	if err != nil {
		return UploadState{}, fmt.Errorf("tiktok init: %w", err)
	}
	if out.PublishID == "" || (!pull && out.UploadURL == "") {
		return UploadState{}, fmt.Errorf("tiktok init: no publish_id or upload_url in the answer")
	}
	st := UploadState{SessionURI: out.UploadURL, ExternalID: out.PublishID}
	if pull {
		st.SessionURI = ""
		st.Offset = v.Bytes // TikTok pulls the file itself
	}
	return st, nil
}

// tiktokPostInfo builds post_info from the person's choices, checked against what the creator
// allows right now (creator_info is read again at post time, so a setting changed on TikTok
// since the dialog still wins). A job without choices (scheduled before they existed, or by the
// autopilot) keeps the earlier behaviour: the fallback privacy level and the creator's own
// interaction settings. The fallback narrows to what the account allows (a private account has
// no PUBLIC_TO_EVERYONE); a person's own choice is never changed.
func tiktokPostInfo(ci tiktokCreator, p Post, fallbackPrivacy string) (map[string]any, error) {
	o := TikTokOptions{PrivacyLevel: allowedPrivacy(ci.PrivacyLevelOptions, fallbackPrivacy), AllowComment: !p.DisableComments, AllowDuet: true, AllowStitch: true}
	if p.TikTok != nil {
		o = *p.TikTok
	}
	if !slices.Contains(ci.PrivacyLevelOptions, o.PrivacyLevel) {
		return nil, fmt.Errorf("this TikTok account does not allow the %s privacy level", o.PrivacyLevel)
	}
	if o.BrandContent && o.PrivacyLevel == "SELF_ONLY" {
		return nil, fmt.Errorf("TikTok does not allow branded content to be private (only me)")
	}
	info := map[string]any{
		"title":           p.Caption,
		"privacy_level":   o.PrivacyLevel,
		"disable_comment": ci.CommentDisabled || !o.AllowComment,
		"disable_duet":    ci.DuetDisabled || !o.AllowDuet,
		"disable_stitch":  ci.StitchDisabled || !o.AllowStitch,
		"is_aigc":         p.AIGenerated,
	}
	if o.BrandOrganic {
		info["brand_organic_toggle"] = true
	}
	if o.BrandContent {
		info["brand_content_toggle"] = true
	}
	return info, nil
}

// privacyWidest orders TikTok's privacy levels from the widest audience to the narrowest.
var privacyWidest = []string{"PUBLIC_TO_EVERYONE", "FOLLOWER_OF_CREATOR", "MUTUAL_FOLLOW_FRIENDS", "SELF_ONLY"}

// allowedPrivacy is the widest level the account allows that is no wider than want. It never
// drops a post meant for an audience to SELF_ONLY, where nobody would see it: then, as when want
// is allowed or not a known level, it returns want so the caller's check refuses the post.
func allowedPrivacy(allowed []string, want string) string {
	i := slices.Index(privacyWidest, want)
	if i < 0 || slices.Contains(allowed, want) {
		return want
	}
	for _, l := range privacyWidest[i+1:] {
		if l != "SELF_ONLY" && slices.Contains(allowed, l) {
			return l
		}
	}
	return want
}

type tiktokInit struct {
	PublishID string `json:"publish_id"`
	UploadURL string `json:"upload_url"`
}

// initPost calls an init path with PULL_FROM_URL or FILE_UPLOAD. nil postInfo sends none.
func (t *TikTokDirect) initPost(ctx context.Context, a Account, v Video, path string, postInfo map[string]any, pull bool) (tiktokInit, error) {
	source := map[string]any{"source": "PULL_FROM_URL", "video_url": v.URL}
	if !pull {
		if v.Bytes <= 0 {
			return tiktokInit{}, fmt.Errorf("unknown file size")
		}
		chunk, count := tiktokChunks(v.Bytes)
		source = map[string]any{"source": "FILE_UPLOAD", "video_size": v.Bytes, "chunk_size": chunk, "total_chunk_count": count}
	}
	in := map[string]any{"source_info": source}
	if postInfo != nil {
		in["post_info"] = postInfo
	}
	var out tiktokInit
	err := t.call(ctx, a, path, in, &out)
	return out, err
}

// Upload PUTs the chunk at st.ChunkIndex. A pulled video has no upload URL and nothing to send.
func (t *TikTokDirect) Upload(ctx context.Context, _ Account, v Video, st UploadState) (UploadState, error) {
	if st.SessionURI == "" {
		st.Offset = v.Bytes
		return st, nil
	}
	chunk, count := tiktokChunks(v.Bytes)
	if st.ChunkIndex >= count {
		st.Offset = v.Bytes
		return st, nil
	}
	from := int64(st.ChunkIndex) * chunk
	to := from + chunk - 1
	if st.ChunkIndex == count-1 {
		to = v.Bytes - 1
	}
	b, err := readRange(ctx, t.HTTP, v.URL, from, to)
	if err != nil {
		return st, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, st.SessionURI, bytes.NewReader(b))
	if err != nil {
		return st, err
	}
	req.ContentLength = int64(len(b))
	req.Header.Set("Content-Type", "video/mp4")
	req.Header.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", from, to, v.Bytes))
	resp, err := t.HTTP.Do(req)
	if err != nil {
		return st, fmt.Errorf("tiktok upload: %w", err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
	if resp.StatusCode != http.StatusPartialContent && resp.StatusCode != http.StatusCreated {
		return st, fmt.Errorf("tiktok upload: chunk %d answered %d", st.ChunkIndex, resp.StatusCode)
	}
	st.ChunkIndex++
	st.Offset = to + 1
	return st, nil
}

// Finish has nothing to send: Direct Post publishes once TikTok has the whole file.
func (*TikTokDirect) Finish(_ context.Context, _ Account, _ Post, st UploadState) (UploadState, error) {
	return st, nil
}

func (t *TikTokDirect) Status(ctx context.Context, a Account, st UploadState) (Result, error) {
	var out struct {
		Status     string   `json:"status"`
		FailReason string   `json:"fail_reason"`
		PostIDs    []string `json:"publicaly_available_post_id"` // TikTok's spelling
	}
	if err := t.call(ctx, a, "/v2/post/publish/status/fetch/", map[string]any{"publish_id": st.ExternalID}, &out); err != nil {
		return Result{}, fmt.Errorf("tiktok status: %w", err)
	}
	switch out.Status {
	case "SEND_TO_USER_INBOX":
		return Result{ExternalID: st.ExternalID, Waiting: true}, nil
	case "PUBLISH_COMPLETE":
		r := Result{Done: true, Published: true, ExternalID: st.ExternalID}
		if len(out.PostIDs) > 0 {
			r.ExternalID = out.PostIDs[0]
			r.Permalink = "https://www.tiktok.com/video/" + out.PostIDs[0]
		}
		return r, nil
	case "FAILED":
		msg := out.FailReason
		if msg == "" {
			msg = "unknown reason"
		}
		if plain := tiktokPlain(msg); plain != msg {
			return Result{Done: true, ExternalID: st.ExternalID, Error: plain}, nil
		}
		return Result{Done: true, ExternalID: st.ExternalID, Error: "TikTok could not post the video: " + msg}, nil
	}
	return Result{ExternalID: st.ExternalID}, nil // PROCESSING_UPLOAD, PROCESSING_DOWNLOAD
}

// call POSTs JSON and unwraps TikTok's {data, error} envelope; error.code "ok" means success.
func (t *TikTokDirect) call(ctx context.Context, a Account, path string, in, data any) error {
	body, _ := json.Marshal(in)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.API+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+a.Token)
	req.Header.Set("Content-Type", "application/json; charset=UTF-8")
	resp, err := t.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	var env struct {
		Data  json.RawMessage `json:"data"`
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&env); err != nil {
		return fmt.Errorf("status %d", resp.StatusCode)
	}
	if env.Error.Code != "" && env.Error.Code != "ok" {
		return fmt.Errorf("%s: %s", env.Error.Code, env.Error.Message)
	}
	if resp.StatusCode >= 300 {
		return fmt.Errorf("status %d", resp.StatusCode)
	}
	if len(env.Data) == 0 {
		return nil
	}
	return json.Unmarshal(env.Data, data)
}
