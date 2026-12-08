package meta

import (
	"context"
	"fmt"
	"net/url"
	"slices"
	"strings"
)

// SubscribePageLeads subscribes the Page to this app's leadgen webhook, so a lead from an instant
// form reaches MarketFlow. Without it Meta keeps the lead on the Page and never calls us (the Lead
// Ads Testing Tool shows "Selected page has no app associated with it").
//
// POST /{page_id}/subscribed_apps replaces the app's whole field list for the Page, so the fields
// the app already has there are read first and kept. It is a no-op when leadgen is already on.
func (c *Client) SubscribePageLeads(ctx context.Context, pageToken, pageID string) error {
	if pageToken == "" || pageID == "" {
		return fmt.Errorf("meta page subscribe: a Page token and Page id are required")
	}
	var app struct {
		ID string `json:"id"`
	}
	if err := c.getJSON(ctx, "/app?"+url.Values{"access_token": {pageToken}}.Encode(), &app); err != nil {
		return fmt.Errorf("meta page subscribe: read app: %w", err)
	}
	var subs struct {
		Data []struct {
			ID     string   `json:"id"`
			Fields []string `json:"subscribed_fields"`
		} `json:"data"`
	}
	path := "/" + url.PathEscape(pageID) + "/subscribed_apps"
	if err := c.getJSON(ctx, path+"?"+url.Values{"access_token": {pageToken}}.Encode(), &subs); err != nil {
		return fmt.Errorf("meta page subscribe: read subscriptions: %w", err)
	}
	fields := []string{}
	for _, s := range subs.Data {
		if s.ID == app.ID {
			fields = append(fields, s.Fields...)
		}
	}
	if slices.Contains(fields, "leadgen") {
		return nil
	}
	fields = append(fields, "leadgen")
	var out struct {
		Success bool `json:"success"`
	}
	form := url.Values{"subscribed_fields": {strings.Join(fields, ",")}, "access_token": {pageToken}}
	if err := c.postJSON(ctx, path, form, &out); err != nil {
		return fmt.Errorf("meta page subscribe: %w", err)
	}
	if !out.Success {
		return fmt.Errorf("meta page subscribe: Meta did not confirm the subscription")
	}
	return nil
}
