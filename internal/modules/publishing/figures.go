package publishing

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/bengobox/marketflow-api/internal/modules/learning"
)

// What a published post got so far, with the permissions the accounts already gave for posting.
// Platform contracts were checked against the official docs on 2026-12-29:
//   - Facebook Page: the likes and comments edges with summary give total_count; a photo post also
//     has shares. The video node has no view count (Video reference).
//   - Instagram with Facebook Login: like_count, comments_count and shares_count on the media.
//     view_count is for Business Discovery only (Instagram Media reference).
//   - YouTube: videos.list part=statistics gives viewCount, likeCount and commentCount.
//   - TikTok: the Content Posting API gives no figures; they need video.list, which waits for
//     TikTok's review of the app.

// FigureReader is an adapter that can read what a post it published got.
type FigureReader interface {
	Platform() string
	Figures(ctx context.Context, acct Account, externalID string) (learning.PostFigures, error)
}

var errNoPostID = errors.New("no platform id stored for this post")

// Figures reads a Page reel or photo post.
func (f *FacebookReels) Figures(ctx context.Context, a Account, externalID string) (learning.PostFigures, error) {
	type total struct {
		Summary struct {
			Total int64 `json:"total_count"`
		} `json:"summary"`
	}
	var out struct {
		Likes    total `json:"likes"`
		Comments total `json:"comments"`
		Shares   struct {
			Count int64 `json:"count"`
		} `json:"shares"`
	}
	fields := "likes.limit(0).summary(true),comments.limit(0).summary(true)"
	if strings.Contains(externalID, "_") { // a post id; a reel is stored by its video id
		fields += ",shares"
	}
	if err := f.graphFields(ctx, a, externalID, fields, &out); err != nil {
		return learning.PostFigures{}, fmt.Errorf("facebook figures: %w", err)
	}
	return learning.PostFigures{Likes: out.Likes.Summary.Total, Comments: out.Comments.Summary.Total, Shares: out.Shares.Count}, nil
}

// Figures reads an Instagram post or reel.
func (g *InstagramReels) Figures(ctx context.Context, a Account, externalID string) (learning.PostFigures, error) {
	var out struct {
		Likes    int64 `json:"like_count"`
		Comments int64 `json:"comments_count"`
		Shares   int64 `json:"shares_count"`
	}
	if err := g.fb.graphFields(ctx, a, externalID, "like_count,comments_count,shares_count", &out); err != nil {
		return learning.PostFigures{}, fmt.Errorf("instagram figures: %w", err)
	}
	return learning.PostFigures{Likes: out.Likes, Comments: out.Comments, Shares: out.Shares}, nil
}

func (f *FacebookReels) graphFields(ctx context.Context, a Account, id, fields string, out any) error {
	if id == "" {
		return errNoPostID
	}
	q := url.Values{"fields": {fields}, "access_token": {a.Token}}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, f.Graph+"/"+url.PathEscape(id)+"?"+q.Encode(), nil)
	if err != nil {
		return err
	}
	return f.do(req, out)
}

// Figures reads a YouTube video's statistics.
func (y *YouTubeShorts) Figures(ctx context.Context, a Account, externalID string) (learning.PostFigures, error) {
	if externalID == "" {
		return learning.PostFigures{}, fmt.Errorf("youtube figures: %w", errNoPostID)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, y.APIBase+"/videos?part=statistics&id="+url.QueryEscape(externalID), nil)
	if err != nil {
		return learning.PostFigures{}, err
	}
	req.Header.Set("Authorization", "Bearer "+a.Token)
	resp, err := y.HTTP.Do(req)
	if err != nil {
		return learning.PostFigures{}, fmt.Errorf("youtube figures: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return learning.PostFigures{}, fmt.Errorf("youtube figures: %w", googleError(resp))
	}
	var out struct {
		Items []struct {
			Statistics struct {
				Views    string `json:"viewCount"`
				Likes    string `json:"likeCount"`
				Comments string `json:"commentCount"`
			} `json:"statistics"`
		} `json:"items"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&out); err != nil {
		return learning.PostFigures{}, fmt.Errorf("youtube figures: %w", err)
	}
	if len(out.Items) == 0 {
		return learning.PostFigures{}, fmt.Errorf("youtube figures: %w", ErrAlreadyGone)
	}
	n := func(s string) int64 { v, _ := strconv.ParseInt(s, 10, 64); return v } // a hidden count is absent
	st := out.Items[0].Statistics
	return learning.PostFigures{Views: n(st.Views), Likes: n(st.Likes), Comments: n(st.Comments)}, nil
}
