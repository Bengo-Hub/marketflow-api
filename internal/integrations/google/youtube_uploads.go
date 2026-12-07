package google

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// ChannelUploads lists the newest videos on a YouTube channel that Google Ads can play (public or
// unlisted; a private video is left out), newest first, up to max (at most 50). It costs 2 quota
// units of the platform's 10,000 a day: the channel's uploads playlist, then one page of it.
// base is the Data API v3 base (YouTubeAPIBase).
func ChannelUploads(ctx context.Context, hc *http.Client, base, token, channelID string, max int) ([]string, error) {
	if token == "" || channelID == "" {
		return nil, fmt.Errorf("youtube: a token and a channel id are needed")
	}
	if max <= 0 || max > 50 {
		max = 50
	}
	if hc == nil {
		hc = http.DefaultClient
	}
	get := func(path string, q url.Values, out any) error {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSuffix(base, "/")+path+"?"+q.Encode(), nil)
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := hc.Do(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		if resp.StatusCode >= 300 {
			return fmt.Errorf("youtube %s %d: %s", path, resp.StatusCode, strings.TrimSpace(string(b[:min(len(b), 200)])))
		}
		return json.Unmarshal(b, out)
	}
	var ch struct {
		Items []struct {
			ContentDetails struct {
				RelatedPlaylists struct {
					Uploads string `json:"uploads"`
				} `json:"relatedPlaylists"`
			} `json:"contentDetails"`
		} `json:"items"`
	}
	if err := get("/channels", url.Values{"part": {"contentDetails"}, "id": {channelID}}, &ch); err != nil {
		return nil, err
	}
	if len(ch.Items) == 0 || ch.Items[0].ContentDetails.RelatedPlaylists.Uploads == "" {
		return nil, nil // a channel with no uploads
	}
	var pl struct {
		Items []struct {
			ContentDetails struct {
				VideoID string `json:"videoId"`
			} `json:"contentDetails"`
			Status struct {
				PrivacyStatus string `json:"privacyStatus"`
			} `json:"status"`
		} `json:"items"`
	}
	q := url.Values{"part": {"contentDetails,status"}, "playlistId": {ch.Items[0].ContentDetails.RelatedPlaylists.Uploads}, "maxResults": {"50"}}
	if err := get("/playlistItems", q, &pl); err != nil {
		return nil, err
	}
	var out []string
	for _, it := range pl.Items {
		if id := it.ContentDetails.VideoID; id != "" && it.Status.PrivacyStatus != "private" && len(out) < max {
			out = append(out, id)
		}
	}
	return out, nil
}
