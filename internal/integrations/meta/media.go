package meta

import (
	"context"
	"fmt"
	"net/url"
	"strconv"
	"strings"
)

// The business's own recent pictures on its Facebook Page and Instagram account, for the Studio's
// picture picker (plan item 35). Both calls only read: a Page's uploaded photos need the Page token
// with pages_read_engagement, an Instagram account's media needs instagram_basic as well.

// SocialPicture is one picture the business posted.
type SocialPicture struct {
	URL       string `json:"url"`
	Caption   string `json:"caption,omitempty"`
	Permalink string `json:"permalink,omitempty"`
	Posted    string `json:"posted,omitempty"`
}

// PagePhotos lists up to limit photos the Page uploaded, newest first
// (GET /{page-id}/photos?type=uploaded). Each photo's largest size is used.
func (c *Client) PagePhotos(ctx context.Context, pageToken, pageID string, limit int) ([]SocialPicture, error) {
	if limit < 1 {
		return nil, nil
	}
	q := url.Values{"type": {"uploaded"}, "fields": {"id,name,link,created_time,images"},
		"limit": {strconv.Itoa(limit)}, "access_token": {pageToken}}
	var out struct {
		Data []struct {
			Name    string `json:"name"`
			Link    string `json:"link"`
			Created string `json:"created_time"`
			Images  []struct {
				Source string `json:"source"`
				Width  int    `json:"width"`
				Height int    `json:"height"`
			} `json:"images"`
		} `json:"data"`
	}
	if err := c.getJSON(ctx, "/"+url.PathEscape(pageID)+"/photos?"+q.Encode(), &out); err != nil {
		return nil, fmt.Errorf("meta page photos: %w", err)
	}
	pics := make([]SocialPicture, 0, len(out.Data))
	for _, p := range out.Data {
		best, area := "", 0
		for _, im := range p.Images {
			if a := im.Width * im.Height; im.Source != "" && (best == "" || a > area) {
				best, area = im.Source, a
			}
		}
		if best == "" {
			continue
		}
		pics = append(pics, SocialPicture{URL: best, Caption: p.Name, Permalink: p.Link, Posted: p.Created})
		if len(pics) >= limit {
			break
		}
	}
	return pics, nil
}

// InstagramMedia lists up to limit pictures from the account's recent posts
// (GET /{ig-user-id}/media). A carousel gives each of its pictures; a video or reel gives its
// cover only when Meta returns one (thumbnail_url), otherwise it is skipped.
func (c *Client) InstagramMedia(ctx context.Context, token, igUserID string, limit int) ([]SocialPicture, error) {
	if limit < 1 {
		return nil, nil
	}
	type item struct {
		MediaType string `json:"media_type"`
		MediaURL  string `json:"media_url"`
		Thumbnail string `json:"thumbnail_url"`
	}
	q := url.Values{"fields": {"id,caption,media_type,media_url,thumbnail_url,permalink,timestamp,children{media_type,media_url,thumbnail_url}"},
		"limit": {strconv.Itoa(limit)}, "access_token": {token}}
	var out struct {
		Data []struct {
			item
			Caption   string `json:"caption"`
			Permalink string `json:"permalink"`
			Timestamp string `json:"timestamp"`
			Children  struct {
				Data []item `json:"data"`
			} `json:"children"`
		} `json:"data"`
	}
	if err := c.getJSON(ctx, "/"+url.PathEscape(igUserID)+"/media?"+q.Encode(), &out); err != nil {
		return nil, fmt.Errorf("meta instagram media: %w", err)
	}
	picture := func(it item) string {
		if strings.EqualFold(it.MediaType, "VIDEO") || strings.EqualFold(it.MediaType, "REELS") {
			return it.Thumbnail
		}
		return it.MediaURL
	}
	var pics []SocialPicture
	for _, m := range out.Data {
		var urls []string
		if strings.EqualFold(m.MediaType, "CAROUSEL_ALBUM") {
			for _, ch := range m.Children.Data {
				urls = append(urls, picture(ch))
			}
		} else {
			urls = append(urls, picture(m.item))
		}
		for _, u := range urls {
			if u == "" {
				continue
			}
			pics = append(pics, SocialPicture{URL: u, Caption: m.Caption, Permalink: m.Permalink, Posted: m.Timestamp})
			if len(pics) >= limit {
				return pics, nil
			}
		}
	}
	return pics, nil
}
