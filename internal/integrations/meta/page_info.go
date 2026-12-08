package meta

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
)

// A Facebook Page's public details, read and written for the presence profile (growth plan
// Phase 7). Checked on the Page reference, Graph v27.0, 2026-12-08: POST /{page-id} with a Page
// token updates about (shown as Description in Edit Page Info), description (Additional
// Information), website, phone and hours. Hours keys are {day}_{1|2}_{open|close}, so a day takes
// at most two ranges; an overnight close may not pass 06:00.

// PageInfo is the part of a Page MarketFlow compares with the presence profile.
type PageInfo struct {
	About       string            `json:"about"`
	Description string            `json:"description"`
	Website     string            `json:"website"`
	Phone       string            `json:"phone"`
	Hours       map[string]string `json:"hours"`
}

// PageInfoFields are the fields PageInfo reads.
const PageInfoFields = "about,description,website,phone,hours"

// GetPageInfo reads the Page's about, description, website, phone and hours with its Page token.
func (c *Client) GetPageInfo(ctx context.Context, pageToken, pageID string) (PageInfo, error) {
	if pageToken == "" || pageID == "" {
		return PageInfo{}, fmt.Errorf("meta page info: a Page token and the Page are required")
	}
	q := url.Values{"fields": {PageInfoFields}, "access_token": {pageToken}}
	var out PageInfo
	if err := c.getJSON(ctx, "/"+url.PathEscape(pageID)+"?"+q.Encode(), &out); err != nil {
		return PageInfo{}, fmt.Errorf("meta page info: %w", err)
	}
	return out, nil
}

// PageUpdate holds the fields to change; nil leaves a field as it is. Hours replaces the Page's
// whole hours with the given keys.
type PageUpdate struct {
	About       *string
	Description *string
	Website     *string
	Phone       *string
	Hours       map[string]string
}

// UpdatePageInfo writes the given fields in one POST /{page-id} with the Page token.
func (c *Client) UpdatePageInfo(ctx context.Context, pageToken, pageID string, u PageUpdate) error {
	if pageToken == "" || pageID == "" {
		return fmt.Errorf("meta page update: a Page token and the Page are required")
	}
	form := url.Values{"access_token": {pageToken}}
	set := func(k string, v *string) {
		if v != nil {
			form.Set(k, strings.TrimSpace(*v))
		}
	}
	set("about", u.About)
	set("description", u.Description)
	set("phone", u.Phone)
	if u.Website != nil {
		if !strings.HasPrefix(strings.TrimSpace(*u.Website), "https://") {
			return fmt.Errorf("meta page update: the website must be an https link")
		}
		set("website", u.Website)
	}
	if u.Hours != nil {
		b, err := json.Marshal(u.Hours)
		if err != nil {
			return err
		}
		form.Set("hours", string(b))
	}
	if len(form) == 1 {
		return nil // nothing to change
	}
	var out struct {
		Success bool `json:"success"`
	}
	if err := c.postJSON(ctx, "/"+url.PathEscape(pageID), form, &out); err != nil {
		return fmt.Errorf("meta page update: %w", err)
	}
	if !out.Success {
		return fmt.Errorf("meta page update: Meta did not confirm the change")
	}
	return nil
}
