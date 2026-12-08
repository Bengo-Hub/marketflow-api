package inbox

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/encryption"
	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/connectedaccount"
	"github.com/bengobox/marketflow-api/internal/integrations/google"
)

// YouTube comments in the inbox (Phase 8 step 5, owner 2026-12-08). YouTube sends no comment
// webhooks, so the worker reads new comments on the channel's videos (commentThreads.list with
// allThreadsRelatedToChannelId, 1 quota unit a page) and replies go out as the channel
// (comments.insert with parentId, 50 units). Both need the youtube.force-ssl scope the YouTube
// connect already asks for.

// YouTubeBase is the Data API root; a variable so tests can point it at a stub.
var YouTubeBase = "https://www.googleapis.com/youtube/v3"

var youtubeHTTP = &http.Client{Timeout: 20 * time.Second}

// YouTubeComment is one top-level comment on the channel's videos.
type YouTubeComment struct {
	ID, VideoID, AuthorChannelID, AuthorName, Text string
	At                                             time.Time
}

// YouTubeComments reads one page of the newest comment threads on a channel's videos. next is the
// page token for the following page ("" when there is none).
func YouTubeComments(ctx context.Context, token, channelID, pageToken string) ([]YouTubeComment, string, error) {
	q := url.Values{"part": {"snippet"}, "allThreadsRelatedToChannelId": {channelID}, "order": {"time"},
		"maxResults": {"50"}, "textFormat": {"plainText"}}
	if pageToken != "" {
		q.Set("pageToken", pageToken)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, YouTubeBase+"/commentThreads?"+q.Encode(), nil)
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	var out struct {
		NextPageToken string `json:"nextPageToken"`
		Items         []struct {
			Snippet struct {
				VideoID         string `json:"videoId"`
				TopLevelComment struct {
					ID      string `json:"id"`
					Snippet struct {
						AuthorDisplayName string `json:"authorDisplayName"`
						AuthorChannelID   struct {
							Value string `json:"value"`
						} `json:"authorChannelId"`
						TextOriginal string    `json:"textOriginal"`
						TextDisplay  string    `json:"textDisplay"`
						PublishedAt  time.Time `json:"publishedAt"`
					} `json:"snippet"`
				} `json:"topLevelComment"`
			} `json:"snippet"`
		} `json:"items"`
	}
	if err := youtubeDo(req, &out); err != nil {
		return nil, "", fmt.Errorf("youtube comments: %w", err)
	}
	list := make([]YouTubeComment, 0, len(out.Items))
	for _, it := range out.Items {
		c := it.Snippet.TopLevelComment
		text := c.Snippet.TextOriginal
		if text == "" {
			text = c.Snippet.TextDisplay
		}
		list = append(list, YouTubeComment{ID: c.ID, VideoID: it.Snippet.VideoID, AuthorChannelID: c.Snippet.AuthorChannelID.Value,
			AuthorName: c.Snippet.AuthorDisplayName, Text: text, At: c.Snippet.PublishedAt})
	}
	return list, out.NextPageToken, nil
}

// YouTubeReply answers a comment as the channel and returns the reply's id.
func YouTubeReply(ctx context.Context, token, parentID, text string) (string, error) {
	if parentID == "" {
		return "", fmt.Errorf("youtube reply: no comment id")
	}
	body, _ := json.Marshal(map[string]any{"snippet": map[string]string{"parentId": parentID, "textOriginal": text}})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, YouTubeBase+"/comments?part=snippet", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	var out struct {
		ID string `json:"id"`
	}
	if err := youtubeDo(req, &out); err != nil {
		return "", fmt.Errorf("youtube reply: %w", err)
	}
	return out.ID, nil
}

func youtubeDo(req *http.Request, out any) error {
	resp, err := youtubeHTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode >= 300 {
		var e struct {
			Error struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		_ = json.Unmarshal(b, &e)
		msg := strings.TrimSpace(e.Error.Message)
		if msg == "" {
			msg = http.StatusText(resp.StatusCode)
		}
		return fmt.Errorf("%d: %s", resp.StatusCode, msg)
	}
	return json.Unmarshal(b, out)
}

// youtubeToken is a fresh access token for the YouTube channel that received the item (Google
// tokens last an hour; google.Tokens renews them).
func youtubeToken(ctx context.Context, db *ent.Client, keys *encryption.KeyProvider, tid uuid.UUID, a *ent.Activity) (string, error) {
	accID, _ := uuid.Parse(str(a.Metadata, "connected_account_id"))
	acc, err := db.ConnectedAccount.Query().
		Where(connectedaccount.IDEQ(accID), connectedaccount.TenantIDEQ(tid), connectedaccount.StatusEQ("active")).Only(ctx)
	if err != nil || keys == nil {
		return "", ErrNoAccount
	}
	return google.NewTokens(db, keys).AccessToken(ctx, acc)
}
