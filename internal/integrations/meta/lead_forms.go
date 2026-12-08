package meta

import (
	"context"
	"fmt"
	"net/url"
	"strconv"
	"time"
)

// FormLead is one instant form submission, ids only: the person is read later from
// /{leadgen_id} by the lead enricher, as for a webhook lead.
type FormLead struct {
	ID          string `json:"id"`
	CreatedTime string `json:"created_time"`
	AdID        string `json:"ad_id"`
	CampaignID  string `json:"campaign_id"`
}

// FormLeads reads one page of a form's leads created after since, with the Page token. after is
// the paging cursor ("" for the first page); next is "" on the last page.
func (c *Client) FormLeads(ctx context.Context, pageToken, formID string, since time.Time, after string) (leads []FormLead, next string, err error) {
	if pageToken == "" || formID == "" {
		return nil, "", fmt.Errorf("meta form leads: a Page token and form id are required")
	}
	q := url.Values{"fields": {"id,created_time,ad_id,campaign_id"}, "limit": {"100"}, "access_token": {pageToken}}
	if !since.IsZero() {
		q.Set("filtering", `[{"field":"time_created","operator":"GREATER_THAN","value":`+strconv.FormatInt(since.Unix(), 10)+`}]`)
	}
	if after != "" {
		q.Set("after", after)
	}
	var out struct {
		Data   []FormLead `json:"data"`
		Paging struct {
			Cursors struct {
				After string `json:"after"`
			} `json:"cursors"`
			Next string `json:"next"`
		} `json:"paging"`
	}
	if err := c.getJSON(ctx, "/"+url.PathEscape(formID)+"/leads?"+q.Encode(), &out); err != nil {
		return nil, "", fmt.Errorf("meta form leads: %w", err)
	}
	if out.Paging.Next != "" {
		next = out.Paging.Cursors.After
	}
	return out.Data, next, nil
}
