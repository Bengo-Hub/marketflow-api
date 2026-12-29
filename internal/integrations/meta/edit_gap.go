package meta

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"time"
)

// Meta takes one change of an ad object every 30 seconds and refuses the next one with code 613,
// subcode 4841018 (developers.facebook.com/documentation/ads-commerce/marketing-api/overview/rate-limiting).
// On 2026-12-28 an owner's second delete of a campaign, 14 seconds after the first, was refused for
// that. Deleting and archiving therefore keep the pause between their own changes of a campaign.

// editGap is that pause with a second to spare (tests shorten it).
var editGap = 31 * time.Second

var (
	// ErrTooSoon says the pause is longer than the caller can wait; the change can be sent later.
	ErrTooSoon = errors.New("Meta takes one change of a campaign every 30 seconds")
	// ErrUnproved says Meta accepted a delete and could not be asked whether it did it.
	ErrUnproved = errors.New("Meta took the delete, but MarketFlow could not check it")
)

// editClock remembers when each campaign was last changed by this process.
type editClock struct {
	mu   sync.Mutex
	last map[string]time.Time
}

// answered counts the pause of a campaign WaitEdit was asked about from Meta's answer: a change
// Meta takes seconds over would otherwise eat up the spare second, and the next one is refused.
func (e *editClock) answered(id string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if t, ok := e.last[id]; ok && time.Now().After(t) {
		e.last[id] = time.Now()
	}
}

// WaitEdit waits until Meta takes another change of the campaign and notes that one is sent. It
// answers ErrTooSoon at once when ctx leaves less than spare after the wait.
func (c *Client) WaitEdit(ctx context.Context, id string, spare time.Duration) error {
	c.edits.mu.Lock()
	now := time.Now()
	wait := max(0, c.edits.last[id].Add(editGap).Sub(now))
	if end, ok := ctx.Deadline(); ok && wait > 0 && now.Add(wait+spare).After(end) {
		c.edits.mu.Unlock()
		return ErrTooSoon
	}
	if c.edits.last == nil || len(c.edits.last) > 1000 {
		kept := map[string]time.Time{}
		for k, t := range c.edits.last {
			if now.Sub(t) < editGap {
				kept[k] = t
			}
		}
		c.edits.last = kept
	}
	c.edits.last[id] = now.Add(wait)
	c.edits.mu.Unlock()
	if wait == 0 {
		return ctx.Err()
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(wait):
		return nil
	}
}

// deleteEvidence is what Meta says about a campaign it was asked to delete and still shows: its
// answer to the delete, the campaign, its ads and the account's last events about it. It goes to
// the log, so the cause can be found; a part Meta will not answer is named with its reason. Only
// the rows of a list are kept: its paging links carry the access token.
func (c *Client) deleteEvidence(ctx context.Context, token, adAccountID, campaignID, answer string) string {
	ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	parts := []string{"delete: " + answer}
	read := func(name, path string, q url.Values, out any, text func() json.RawMessage) {
		q.Set("access_token", token)
		if err := c.getJSON(ctx, path+"?"+q.Encode(), out); err != nil {
			parts = append(parts, name+": "+truncate(err.Error(), 200))
			return
		}
		parts = append(parts, name+": "+truncate(string(text()), 900))
	}
	list := func(name, path string, q url.Values) {
		var out struct {
			Data json.RawMessage `json:"data"`
		}
		read(name, path, q, &out, func() json.RawMessage { return out.Data })
	}
	id := "/" + url.PathEscape(campaignID)
	var campaign json.RawMessage
	read("campaign", id, url.Values{"fields": {"id,status,configured_status,effective_status,objective,buying_type,created_time,updated_time,stop_time,source_campaign_id,boosted_object_id,issues_info"}},
		&campaign, func() json.RawMessage { return campaign })
	list("ads", id+"/ads", url.Values{"fields": {"id,status,effective_status,updated_time"}, "limit": {"5"}})
	list("events", "/"+actPrefix(url.PathEscape(adAccountID))+"/activities", url.Values{
		"fields": {"event_type,event_time,object_id,object_type,application_name,extra_data"}, "oid": {campaignID}, "limit": {"8"}})
	return strings.Join(parts, " | ")
}

// answerOf is a short record of Meta's answer to a delete: its words and the trace id Meta's
// support asks for.
func answerOf(status int, body []byte, trace string) string {
	return fmt.Sprintf("HTTP %d %s trace %s", status, truncate(strings.TrimSpace(string(body)), 300), trace)
}
