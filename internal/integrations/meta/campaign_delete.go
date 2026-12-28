package meta

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Deleting a campaign, proved. On 2026-12-27 an owner deleted the same campaigns up to three times:
// Meta refused each delete with "does not exist, cannot be loaded due to missing permissions, or
// does not support this operation", MarketFlow read that as "already gone" and said deleted.
// So nothing here counts as deleted until Meta's own answer about the campaign says so.
// Rules read 2026-12-28: developers.facebook.com/docs/marketing-api/best-practices/storing_adobjects
// (a deleted campaign can still be read by its id, with status DELETED) and
// .../ad-creative/asset-feed-spec/dynamic-creative (a dynamic creative ad goes with its ad set).

const (
	statusDeleted  = "DELETED"
	statusArchived = "ARCHIVED"
	// maxCampaignPages bounds the reads of one account's campaign list.
	maxCampaignPages = 10
	// deleteChecks is how often the campaign is read again after Meta accepted a delete.
	deleteChecks = 3
)

// deleteCheckWait is the pause between those reads (tests shorten it).
var deleteCheckWait = 700 * time.Millisecond

// StillThereError says Meta was reached and the campaign is still there, with Meta's own reason.
type StillThereError struct {
	Status string // the campaign's status on Meta now
	Reason error  // Meta's words, nil when it accepted the request and changed nothing
	// Evidence is what Meta says about the campaign, for the log (deleteEvidence).
	Evidence string
}

// Error says so when Meta answers "success" and changes nothing, as it did for ten paused campaigns
// made outside MarketFlow (2026-12-28).
func (e *StillThereError) Error() string {
	if e.Reason == nil {
		return "Meta answered yes but still shows the campaign as " + strings.ToLower(e.Status)
	}
	return e.Reason.Error()
}

// Running says the campaign may still spend.
func (e *StillThereError) Running() bool {
	switch strings.ToUpper(e.Status) {
	case "PAUSED", statusArchived, statusDeleted:
		return false
	}
	return true
}

func (e *StillThereError) Unwrap() error { return e.Reason }

// Transient says the request may work later as it is: no answer, a server fault or a rate limit.
func Transient(err error) bool {
	var ge *GraphError
	if !errors.As(err, &ge) {
		return err != nil
	}
	return ge.Status >= http.StatusInternalServerError || ge.RateLimited() || ge.Code == 1 || ge.Code == 2 || ge.Code == 4
}

// notReadable is Meta's one answer for "no such object", "no permission" and "not supported".
func notReadable(err error) bool {
	var ge *GraphError
	if !errors.As(err, &ge) || ge.Code != 100 {
		return false
	}
	return ge.Subcode == 33 || strings.Contains(strings.ToLower(ge.Message), "does not exist")
}

// secondTry is what a second change of the campaign and its proof take: without that much time left
// RemoveCampaign answers after the first one, so an owner does not wait half a minute for it.
var secondTry = 15 * time.Second

// RemoveCampaign deletes a campaign and returns nil only when Meta shows it as deleted. A refused
// delete is tried once more through the campaign's ad sets, which is how Meta takes out dynamic
// creative ads, and then (when ctx leaves the time Meta wants between two changes) on the campaign
// again. A *StillThereError means Meta answered and the campaign is still there.
func (c *Client) RemoveCampaign(ctx context.Context, token, adAccountID, campaignID string) error {
	if err := c.WaitEdit(ctx, campaignID, secondTry); err != nil {
		return err
	}
	answer, first := c.deleteOnce(ctx, token, campaignID)
	if first != nil && (Transient(first) || NeedsPerson(first)) {
		return first
	}
	status, err := c.settledStatus(ctx, token, adAccountID, campaignID, statusDeleted, first == nil)
	switch {
	case err != nil && first == nil:
		return fmt.Errorf("%w: %w", ErrUnproved, err) // not called deleted
	case err != nil:
		return first
	case status == statusDeleted:
		return nil
	}
	reason := first
	sets, err := c.campaignAdSets(ctx, token, campaignID)
	if err != nil && reason == nil {
		reason = err
	}
	for _, id := range sets {
		if err := c.setStatus(ctx, token, id, statusDeleted); err != nil && !notReadable(err) {
			reason = err // the ad set's own refusal says more than the campaign's
		}
	}
	second := c.WaitEdit(ctx, campaignID, secondTry)
	if second == nil {
		second = c.setStatus(ctx, token, campaignID, statusDeleted)
		if second != nil && !Transient(second) && (reason == nil || notReadable(reason) && !notReadable(second)) {
			reason = second
		}
	}
	now, err := c.settledStatus(ctx, token, adAccountID, campaignID, statusDeleted, second == nil)
	if err == nil && now == statusDeleted {
		return nil
	}
	if err == nil {
		status = now
	}
	return &StillThereError{Status: status, Reason: reason, Evidence: c.deleteEvidence(ctx, token, adAccountID, campaignID, answer)}
}

// ArchiveCampaign ends a campaign and keeps its results. It is proved like a delete: Meta's
// "success" counts only when Meta then shows the campaign as archived. A *StillThereError means it
// does not.
func (c *Client) ArchiveCampaign(ctx context.Context, token, adAccountID, campaignID string) error {
	if err := c.WaitEdit(ctx, campaignID, 4*time.Second); err != nil {
		return err
	}
	err := c.setStatus(ctx, token, campaignID, statusArchived)
	if err != nil && (Transient(err) || NeedsPerson(err)) {
		return err
	}
	status, serr := c.settledStatus(ctx, token, adAccountID, campaignID, statusArchived, err == nil)
	if serr != nil {
		return err // refused, or accepted and only the reading back failed (nil)
	}
	if status == statusArchived || status == statusDeleted {
		return nil
	}
	return &StillThereError{Status: status, Reason: err}
}

// settledStatus reads the status, a few times when Meta accepted the change to want (its reads can
// lag). A campaign that is deleted is settled whatever was asked.
func (c *Client) settledStatus(ctx context.Context, token, adAccountID, campaignID, want string, accepted bool) (string, error) {
	status, err := c.campaignStatus(ctx, token, adAccountID, campaignID)
	for i := 1; accepted && i < deleteChecks && err == nil && status != want && status != statusDeleted; i++ {
		select {
		case <-ctx.Done():
			return status, ctx.Err()
		case <-time.After(deleteCheckWait):
		}
		status, err = c.campaignStatus(ctx, token, adAccountID, campaignID)
	}
	return status, err
}

// campaignStatus is the campaign's own status on Meta. When Meta will not read it by id, the
// account's list decides: a campaign missing from the whole list is deleted.
func (c *Client) campaignStatus(ctx context.Context, token, adAccountID, campaignID string) (string, error) {
	q := url.Values{"access_token": {token}, "fields": {"id,status"}}
	var out AccountCampaign
	err := c.getJSON(ctx, "/"+url.PathEscape(campaignID)+"?"+q.Encode(), &out)
	if err == nil {
		return out.Status, nil
	}
	if !notReadable(err) {
		return "", err
	}
	after := ""
	for page := 0; page < maxCampaignPages; page++ {
		q := url.Values{"access_token": {token}, "fields": {"id,status"}, "limit": {"500"},
			"effective_status": {`["ACTIVE","PAUSED","ARCHIVED","IN_PROCESS","WITH_ISSUES"]`}}
		rows, next, err := c.campaignPage(ctx, adAccountID, q, after)
		if err != nil {
			return "", err
		}
		for _, r := range rows {
			if r.ID == campaignID {
				return r.Status, nil
			}
		}
		if next == "" {
			return statusDeleted, nil
		}
		after = next
	}
	return "", fmt.Errorf("meta: the campaign list is too long to check")
}

// campaignPage reads one page of an ad account's campaigns and the cursor of the next one.
func (c *Client) campaignPage(ctx context.Context, adAccountID string, q url.Values, after string) ([]AccountCampaign, string, error) {
	if after != "" {
		q.Set("after", after)
	}
	var out struct {
		Data   []AccountCampaign `json:"data"`
		Paging struct {
			Next    string `json:"next"`
			Cursors struct {
				After string `json:"after"`
			} `json:"cursors"`
		} `json:"paging"`
	}
	if err := c.getJSON(ctx, "/"+actPrefix(url.PathEscape(adAccountID))+"/campaigns?"+q.Encode(), &out); err != nil {
		return nil, "", err
	}
	if out.Paging.Next == "" {
		return out.Data, "", nil
	}
	return out.Data, out.Paging.Cursors.After, nil
}

func (c *Client) campaignAdSets(ctx context.Context, token, campaignID string) ([]string, error) {
	var out struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	q := url.Values{"access_token": {token}, "fields": {"id"}, "limit": {"100"}}
	if err := c.getJSON(ctx, "/"+url.PathEscape(campaignID)+"/adsets?"+q.Encode(), &out); err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(out.Data))
	for _, s := range out.Data {
		ids = append(ids, s.ID)
	}
	return ids, nil
}

// setStatus changes the status of a campaign or ad set and checks that Meta says it did.
func (c *Client) setStatus(ctx context.Context, token, id, status string) error {
	b, err := c.postForm(ctx, fmt.Sprintf("%s/%s/%s", c.baseURL, c.version, url.PathEscape(id)),
		url.Values{"access_token": {token}, "status": {status}})
	if err != nil {
		return err
	}
	return refusedQuietly(b)
}

// refusedQuietly is the error of an answer that came with HTTP 200 and success false.
func refusedQuietly(b []byte) error {
	var out struct {
		Success *bool `json:"success"`
	}
	if json.Unmarshal(b, &out) == nil && out.Success != nil && !*out.Success {
		return &GraphError{Status: http.StatusOK, Message: "Meta answered that the change was not made"}
	}
	return nil
}
