package meta

import (
	"context"
	"errors"
	"fmt"
	"net/url"
)

// ErrThumbnailNotReady means Meta has not made thumbnails for the video yet (still processing).
var ErrThumbnailNotReady = errors.New("meta video thumbnail: the video is still processing")

// VideoThumbnail is the picture Meta made for an uploaded ad video: the preferred one, else the
// first. A video creative needs one (video_data.image_url or image_hash), and MarketFlow's own
// renders carry no separate poster frame.
func (c *Client) VideoThumbnail(ctx context.Context, token, videoID string) (string, error) {
	if token == "" || videoID == "" {
		return "", fmt.Errorf("meta video thumbnail: a token and video id are required")
	}
	q := url.Values{"fields": {"uri,is_preferred"}, "access_token": {token}}
	var out struct {
		Data []struct {
			URI       string `json:"uri"`
			Preferred bool   `json:"is_preferred"`
		} `json:"data"`
	}
	if err := c.getJSON(ctx, "/"+url.PathEscape(videoID)+"/thumbnails?"+q.Encode(), &out); err != nil {
		return "", fmt.Errorf("meta video thumbnail: %w", err)
	}
	first := ""
	for _, t := range out.Data {
		if t.URI == "" {
			continue
		}
		if t.Preferred {
			return t.URI, nil
		}
		if first == "" {
			first = t.URI
		}
	}
	if first == "" {
		return "", ErrThumbnailNotReady
	}
	return first, nil
}
