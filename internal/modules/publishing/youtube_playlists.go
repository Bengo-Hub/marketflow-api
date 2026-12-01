package publishing

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	sharedcache "github.com/Bengo-Hub/cache"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent/connectedaccount"
	"github.com/bengobox/marketflow-api/internal/httpapi"
)

// YouTube playlists (owner, 2026-11-30): the post dialog lists the channel's playlists, the person
// picks some or names a new one (prefilled with the ad's offering), and the video goes into them
// once uploaded. MarketFlow's YouTube connection already holds youtube.force-ssl, which the Data
// API accepts for playlists.list (1 quota unit a page), playlists.insert and playlistItems.insert
// (50 units each), read 2026-11-30 (developers.google.com/youtube/v3/docs/playlistItems/insert).
// The list is read at most 4 pages (200 playlists) and kept 10 minutes per channel; adding is
// best effort after the upload, never a reason to fail the post, and never repeated on a retry.

// YouTubeOptions is what the person chose for a YouTube post (job metadata "youtube").
type YouTubeOptions struct {
	PlaylistIDs []string `json:"playlist_ids,omitempty"`
	NewPlaylist string   `json:"new_playlist,omitempty"`
	// Privacy overrides the uploader's privacy for this post (public, unlisted or private) and
	// KeepShape sends the video in its own shape, not as a 9:16 copy: an approved upload for Google
	// Ads goes unlisted in landscape, square or vertical (adsetup auto_assets.go, plan M2).
	Privacy   string `json:"privacy,omitempty"`
	KeepShape bool   `json:"keep_shape,omitempty"`
}

// Playlist is one of the channel's playlists.
type Playlist struct {
	ID      string `json:"id"`
	Title   string `json:"title"`
	Privacy string `json:"privacy,omitempty"`
	Items   int    `json:"items"`
}

// Playlist limits.
const (
	maxPostPlaylists   = 5
	maxPlaylistTitle   = 150
	playlistPages      = 4
	playlistCacheTTL   = 10 * time.Minute
	playlistCallBudget = 20 * time.Second
)

var playlistIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{2,64}$`)

// clean checks the options, nil when there is nothing to do.
func (o *YouTubeOptions) clean() (*YouTubeOptions, error) {
	if o == nil {
		return nil, nil
	}
	out := &YouTubeOptions{NewPlaylist: strings.TrimSpace(strings.NewReplacer("<", "", ">", "").Replace(o.NewPlaylist))}
	if utf8.RuneCountInString(out.NewPlaylist) > maxPlaylistTitle {
		return nil, fmt.Errorf("a playlist name is at most %d characters", maxPlaylistTitle)
	}
	seen := map[string]bool{}
	for _, id := range o.PlaylistIDs {
		id = strings.TrimSpace(id)
		if id == "" || seen[id] {
			continue
		}
		if !playlistIDPattern.MatchString(id) {
			return nil, errors.New("a playlist id is not valid")
		}
		seen[id] = true
		out.PlaylistIDs = append(out.PlaylistIDs, id)
	}
	if n := len(out.PlaylistIDs); n > maxPostPlaylists || (n == maxPostPlaylists && out.NewPlaylist != "") {
		return nil, fmt.Errorf("add the video to at most %d playlists", maxPostPlaylists)
	}
	switch o.Privacy {
	case "public", "unlisted", "private":
		out.Privacy = o.Privacy
	}
	out.KeepShape = o.KeepShape
	if len(out.PlaylistIDs) == 0 && out.NewPlaylist == "" && out.Privacy == "" && !out.KeepShape {
		return nil, nil
	}
	return out, nil
}

// youtubeDo sends one Data API call with the channel's token and decodes the answer.
func youtubeDo(ctx context.Context, hc *http.Client, method, u, token string, body, out any) error {
	ctx, cancel := context.WithTimeout(ctx, playlistCallBudget)
	defer cancel()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, rd)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json; charset=UTF-8")
	}
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return googleError(resp)
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(out)
}

// ListPlaylists reads the channel's own playlists (mine=true), at most playlistPages pages.
func ListPlaylists(ctx context.Context, hc *http.Client, apiBase, token string) ([]Playlist, error) {
	var out []Playlist
	page := ""
	for i := 0; i < playlistPages; i++ {
		q := url.Values{"part": {"snippet,status,contentDetails"}, "mine": {"true"}, "maxResults": {"50"}}
		if page != "" {
			q.Set("pageToken", page)
		}
		var res struct {
			NextPageToken string `json:"nextPageToken"`
			Items         []struct {
				ID      string `json:"id"`
				Snippet struct {
					Title string `json:"title"`
				} `json:"snippet"`
				Status struct {
					PrivacyStatus string `json:"privacyStatus"`
				} `json:"status"`
				ContentDetails struct {
					ItemCount int `json:"itemCount"`
				} `json:"contentDetails"`
			} `json:"items"`
		}
		if err := youtubeDo(ctx, hc, http.MethodGet, strings.TrimSuffix(apiBase, "/")+"/playlists?"+q.Encode(), token, nil, &res); err != nil {
			return nil, fmt.Errorf("youtube playlists: %w", err)
		}
		for _, it := range res.Items {
			out = append(out, Playlist{ID: it.ID, Title: it.Snippet.Title, Privacy: it.Status.PrivacyStatus, Items: it.ContentDetails.ItemCount})
		}
		if page = res.NextPageToken; page == "" {
			break
		}
	}
	return out, nil
}

// CreatePlaylist makes a playlist on the channel and returns its id.
func CreatePlaylist(ctx context.Context, hc *http.Client, apiBase, token, title, privacy string) (string, error) {
	if privacy == "" {
		privacy = "public"
	}
	body := map[string]any{"snippet": map[string]any{"title": title}, "status": map[string]any{"privacyStatus": privacy}}
	var res struct {
		ID string `json:"id"`
	}
	if err := youtubeDo(ctx, hc, http.MethodPost, strings.TrimSuffix(apiBase, "/")+"/playlists?part=snippet,status", token, body, &res); err != nil {
		return "", fmt.Errorf("youtube new playlist: %w", err)
	}
	if res.ID == "" {
		return "", errors.New("youtube new playlist: no id in the answer")
	}
	return res.ID, nil
}

// AddToPlaylist puts a video at the end of a playlist.
func AddToPlaylist(ctx context.Context, hc *http.Client, apiBase, token, playlistID, videoID string) error {
	body := map[string]any{"snippet": map[string]any{"playlistId": playlistID,
		"resourceId": map[string]any{"kind": "youtube#video", "videoId": videoID}}}
	if err := youtubeDo(ctx, hc, http.MethodPost, strings.TrimSuffix(apiBase, "/")+"/playlistItems?part=snippet", token, body, nil); err != nil {
		return fmt.Errorf("youtube playlist %s: %w", playlistID, err)
	}
	return nil
}

// addToPlaylists runs after the upload: a new playlist is made once (its id kept in the state),
// and each playlist gets the video once. Failures are kept in st.PlaylistErrors, never returned.
func (y *YouTubeShorts) addToPlaylists(ctx context.Context, a Account, p Post, st UploadState) UploadState {
	o := p.YouTube
	if o == nil || st.ExternalID == "" {
		return st
	}
	done := map[string]bool{}
	for _, id := range st.Playlists {
		done[id] = true
	}
	ids := append([]string{}, o.PlaylistIDs...)
	if o.NewPlaylist != "" {
		if st.NewPlaylistID == "" && !st.NewPlaylistTried {
			st.NewPlaylistTried = true
			id, err := CreatePlaylist(ctx, y.HTTP, y.APIBase, a.Token, o.NewPlaylist, y.Privacy)
			if err != nil {
				st.PlaylistErrors = append(st.PlaylistErrors, err.Error())
			}
			st.NewPlaylistID = id
		}
		if st.NewPlaylistID != "" {
			ids = append(ids, st.NewPlaylistID)
		}
	}
	for _, id := range ids {
		if done[id] {
			continue
		}
		done[id] = true // tried once: a refusal is not sent again on a retry
		if err := AddToPlaylist(ctx, y.HTTP, y.APIBase, a.Token, id, st.ExternalID); err != nil {
			st.PlaylistErrors = append(st.PlaylistErrors, err.Error())
		}
		st.Playlists = append(st.Playlists, id)
	}
	return st
}

// playlistCache keeps each channel's list for playlistCacheTTL (bounded entries per replica).
var playlistCache = sharedcache.NewLocal[string, []Playlist](500, playlistCacheTTL)

// YouTubePlaylists handles GET /api/v1/publishing/accounts/{id}/youtube-playlists?refresh=1: the
// channel's playlists for the post dialog, kept 10 minutes (refresh reads again, at most once a
// minute per channel).
// @Summary A YouTube channel's playlists for the post dialog
// @Tags Publishing
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param id path string true "Connected account id (a YouTube channel)"
// @Success 200 {object} map[string]interface{}
// @Failure 409 {object} httpapi.ErrorResponse
// @Security bearerAuth
// @Router /publishing/accounts/{id}/youtube-playlists [get]
func (h *Handler) YouTubePlaylists(w http.ResponseWriter, r *http.Request) {
	tid, ok := tenantOf(w, r)
	if !ok {
		return
	}
	aid, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_account", "invalid account id", nil)
		return
	}
	ctx := r.Context()
	isYouTube, err := h.Store.DB.ConnectedAccount.Query().
		Where(connectedaccount.IDEQ(aid), connectedaccount.TenantIDEQ(tid),
			connectedaccount.AccountTypeEQ(accountYouTubeChannel), connectedaccount.StatusEQ("active")).
		Exist(ctx)
	if err != nil {
		h.fail(w, err)
		return
	}
	if !isYouTube {
		httpapi.Error(w, http.StatusBadRequest, "invalid_account", "not a connected YouTube channel", nil)
		return
	}
	key := aid.String()
	refresh := r.URL.Query().Get("refresh") == "1" && sharedcache.ClaimPeriod(ctx, "mf:yt-playlists:"+key, time.Minute)
	if list, ok := playlistCache.Get(key); ok && !refresh {
		httpapi.JSON(w, http.StatusOK, map[string]any{"playlists": list})
		return
	}
	var src Accounts = h.Store
	if h.Tokens != nil {
		src = h.Tokens
	}
	acc, err := src.Account(ctx, tid.String(), aid.String())
	if err != nil {
		var te *AccountTokenError
		if errors.As(err, &te) {
			httpapi.Error(w, http.StatusConflict, "reconnect_required", te.Error(), nil)
			return
		}
		h.fail(w, err)
		return
	}
	base := h.YouTubeAPIBase
	if base == "" {
		base = YouTubeAPIBase
	}
	list, err := ListPlaylists(ctx, playlistHTTP, base, acc.Token)
	if err != nil {
		h.Logger.Warn("youtube playlists failed", zap.String("account", key), zap.Error(err))
		httpapi.Error(w, http.StatusBadGateway, "youtube_unavailable", "YouTube did not list the playlists just now. Try again in a minute.", nil)
		return
	}
	if list == nil {
		list = []Playlist{}
	}
	playlistCache.Set(key, list)
	httpapi.JSON(w, http.StatusOK, map[string]any{"playlists": list})
}

var playlistHTTP = &http.Client{Timeout: 30 * time.Second}
