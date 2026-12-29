package meta

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

// deleteGraph is a Meta that keeps one campaign (120, with ad set 55) and answers like the real one.
type deleteGraph struct {
	status    string // the campaign's own status
	unread    bool   // a read by id answers "does not exist, missing permissions or not supported"
	listed    bool   // the account's list still shows it
	refuse    string // the error body of a delete of the campaign while its ad set stands
	setsGone  bool   // the ad set was deleted
	bySets    bool   // the campaign can go once its ad set is gone (dynamic creative)
	noArchive bool
	silent    bool // a delete answers success and changes nothing
	// quietArchive: an archive answers success and changes nothing.
	quietArchive bool
	quick        string        // the error body of a change that comes too soon after the last one
	lateGone     int           // a silent delete is done after this many deletes
	slow         time.Duration // what Meta takes over a change
	last         time.Time
	calls        []string
}

const vagueRefusal = `{"error":{"message":"Unsupported delete request. Object with ID '120' does not exist, cannot be loaded due to missing permissions, or does not support this operation","code":100,"error_subcode":33}}`

func (g *deleteGraph) client(t *testing.T) *Client {
	t.Helper()
	deleteCheckWait, editGap = time.Millisecond, 20*time.Millisecond
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		form, _ := url.ParseQuery(string(b))
		path := strings.TrimPrefix(r.URL.Path, "/"+GraphVersion)
		g.calls = append(g.calls, r.Method+" "+path+" "+form.Get("status"))
		fail := func(body string) {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, body)
		}
		ok := func() { _, _ = io.WriteString(w, `{"success":true}`) }
		if path == "/120" && r.Method != http.MethodGet {
			soon := time.Since(g.last) < 19*time.Millisecond
			time.Sleep(g.slow)
			g.last = time.Now()
			if soon && g.quick != "" {
				fail(g.quick)
				return
			}
		}
		switch {
		case path == "/120/ads" || path == "/act_1/activities":
			_, _ = io.WriteString(w, `{"data":[{"event_type":"update_campaign_run_status"}],"paging":{"next":"https://graph.example/next?access_token=tok-secret"}}`)
		case path == "/act_1/campaigns":
			if g.listed {
				_, _ = fmt.Fprintf(w, `{"data":[{"id":"120","status":%q}]}`, g.status)
				return
			}
			_, _ = io.WriteString(w, `{"data":[{"id":"999","status":"ACTIVE"}]}`)
		case path == "/120/adsets":
			_, _ = io.WriteString(w, `{"data":[{"id":"55"}]}`)
		case path == "/55":
			g.setsGone = true
			ok()
		case r.Method == http.MethodGet:
			if g.unread {
				fail(vagueRefusal)
				return
			}
			_, _ = fmt.Fprintf(w, `{"id":"120","status":%q}`, g.status)
		case form.Get("status") == "ARCHIVED":
			if g.noArchive {
				fail(`{"error":{"message":"Archive refused","code":100}}`)
				return
			}
			if !g.quietArchive {
				g.status = "ARCHIVED"
			}
			ok()
		case g.silent:
			if g.lateGone--; g.lateGone == 0 {
				g.status, g.listed = "DELETED", false
			}
			ok()
		case g.refuse != "" && !(g.bySets && g.setsGone):
			fail(g.refuse)
		default:
			g.status, g.listed = "DELETED", false
			ok()
		}
	}))
	t.Cleanup(srv.Close)
	c := NewClient("")
	c.baseURL = srv.URL
	return c
}

func TestRemoveCampaignProvesTheDelete(t *testing.T) {
	ctx := context.Background()

	g := &deleteGraph{status: "PAUSED", listed: true}
	if err := g.client(t).RemoveCampaign(ctx, "tok", "act_1", "120"); err != nil || g.status != "DELETED" {
		t.Fatalf("plain delete: %v, now %s", err, g.status)
	}

	// 2026-12-27: Meta refused with its catch-all text and MarketFlow said "deleted".
	g = &deleteGraph{status: "PAUSED", listed: true, refuse: vagueRefusal}
	err := g.client(t).RemoveCampaign(ctx, "tok", "1", "120")
	var still *StillThereError
	if !errors.As(err, &still) || still.Status != "PAUSED" || !strings.Contains(err.Error(), "does not support this operation") {
		t.Fatalf("a refused delete must be an error with Meta's words: %v", err)
	}

	// The same text for a campaign Meta will not read by id: the account's list decides.
	g = &deleteGraph{status: "PAUSED", unread: true, listed: true, refuse: vagueRefusal}
	if err := g.client(t).RemoveCampaign(ctx, "tok", "1", "120"); !errors.As(err, &still) {
		t.Fatalf("still in the list, so still there: %v", err)
	}
	g = &deleteGraph{unread: true, listed: false, refuse: vagueRefusal}
	if err := g.client(t).RemoveCampaign(ctx, "tok", "1", "120"); err != nil {
		t.Fatalf("missing from the list, so gone: %v", err)
	}

	// A dynamic creative campaign goes once its ad set is gone.
	g = &deleteGraph{status: "PAUSED", listed: true, refuse: vagueRefusal, bySets: true}
	if err := g.client(t).RemoveCampaign(ctx, "tok", "1", "120"); err != nil || g.status != "DELETED" {
		t.Fatalf("through its ad sets: %v, calls %v", err, g.calls)
	}

	// Meta says success and changes nothing.
	g = &deleteGraph{status: "PAUSED", listed: true, silent: true}
	if err := g.client(t).RemoveCampaign(ctx, "tok", "1", "120"); !errors.As(err, &still) || still.Reason != nil {
		t.Fatalf("an accepted delete that did nothing is not a delete: %v", err)
	}
	// What Meta says about it is kept for the log, never the access token of its paging links.
	if e := still.Evidence; !strings.Contains(e, `HTTP 200 {"success":true}`) || !strings.Contains(e, "update_campaign_run_status") || strings.Contains(e, "tok-secret") {
		t.Fatalf("evidence: %s", e)
	}
	if still.Running() || !(&StillThereError{Status: "ACTIVE"}).Running() {
		t.Fatal("only a paused campaign spends nothing")
	}
}

const tooQuick = `{"error":{"message":"Too many changes","code":613,"error_subcode":4841018}}`

// Meta takes one change of a campaign every 30 seconds: with time left the second one waits for it,
// without it the first answer stands (2026-12-28: a delete 14 s after another was refused).
func TestRemoveCampaignKeepsMetasPause(t *testing.T) {
	g := &deleteGraph{status: "PAUSED", listed: true, silent: true, quick: tooQuick, lateGone: 2}
	if err := g.client(t).RemoveCampaign(context.Background(), "tok", "1", "120"); err != nil || g.status != "DELETED" {
		t.Fatalf("the second delete waits and works: %v, calls %v", err, g.calls)
	}

	// Meta counts from the end of a change it takes long over.
	g = &deleteGraph{status: "PAUSED", listed: true, silent: true, quick: tooQuick, lateGone: 2, slow: 15 * time.Millisecond}
	if err := g.client(t).RemoveCampaign(context.Background(), "tok", "1", "120"); err != nil || g.status != "DELETED" {
		t.Fatalf("the pause starts at Meta's answer: %v, calls %v", err, g.calls)
	}

	g = &deleteGraph{status: "PAUSED", listed: true, silent: true, quick: tooQuick}
	c := g.client(t)
	editGap = time.Minute
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var still *StillThereError
	if err := c.RemoveCampaign(ctx, "tok", "1", "120"); !errors.As(err, &still) || still.Reason != nil {
		t.Fatalf("no time for a second change: %v", err)
	}
	n := 0
	for _, call := range g.calls {
		if strings.HasPrefix(call, "DELETE /120") || strings.HasPrefix(call, "POST /120") {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("one change only, got %v", g.calls)
	}
	if err := c.RemoveCampaign(ctx, "tok", "1", "120"); !errors.Is(err, ErrTooSoon) {
		t.Fatalf("asked again at once: %v", err)
	}
	if err := c.WaitEdit(ctx, "other", time.Second); err != nil {
		t.Fatalf("the pause is per campaign: %v", err)
	}
}

// A fault that may pass is handed back at once: no ad set is touched on the way.
func TestRemoveCampaignStopsOnAPassingFault(t *testing.T) {
	g := &deleteGraph{status: "ACTIVE", listed: true, refuse: `{"error":{"message":"User request limit reached","code":17}}`}
	err := g.client(t).RemoveCampaign(context.Background(), "tok", "1", "120")
	var still *StillThereError
	if err == nil || errors.As(err, &still) || g.setsGone || len(g.calls) != 1 {
		t.Fatalf("rate limit: %v, calls %v", err, g.calls)
	}
}

func TestArchiveCampaign(t *testing.T) {
	g := &deleteGraph{status: "PAUSED", listed: true}
	if err := g.client(t).ArchiveCampaign(context.Background(), "tok", "1", "120"); err != nil || g.status != "ARCHIVED" {
		t.Fatalf("archive: %v %s", err, g.status)
	}
	g = &deleteGraph{status: "PAUSED", listed: true, noArchive: true}
	var still *StillThereError
	if err := g.client(t).ArchiveCampaign(context.Background(), "tok", "1", "120"); !errors.As(err, &still) || still.Status != "PAUSED" {
		t.Fatalf("a refused archive: %v", err)
	}
	// 2026-12-28: Meta answered success to ten archives and kept every campaign paused.
	g = &deleteGraph{status: "PAUSED", listed: true, quietArchive: true}
	err := g.client(t).ArchiveCampaign(context.Background(), "tok", "1", "120")
	if !errors.As(err, &still) || still.Reason != nil || !strings.Contains(err.Error(), "still shows the campaign as paused") {
		t.Fatalf("an accepted archive that did nothing is not an archive: %v", err)
	}
}

// The list reads every page: an account with more than 100 campaigns hid the older ones.
func TestListCampaignsReadsEveryPage(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("after") == "" {
			_, _ = io.WriteString(w, `{"data":[{"id":"1"}],"paging":{"next":"https://graph/next","cursors":{"after":"c1"}}}`)
			return
		}
		_, _ = io.WriteString(w, `{"data":[{"id":"2"}],"paging":{"cursors":{"after":"c2"}}}`)
	}))
	defer srv.Close()
	c := NewClient("")
	c.baseURL = srv.URL
	got, err := c.ListCampaigns(context.Background(), "tok", "act_1", time.Now(), time.Now())
	if err != nil || len(got) != 2 || got[1].ID != "2" {
		t.Fatalf("pages: %+v %v", got, err)
	}
}

// A request that gets no answer never carries the access token into its error.
func TestErrorsNeverCarryTheToken(t *testing.T) {
	c := NewClient("")
	c.baseURL = "http://127.0.0.1:1"
	err := c.DeleteCampaign(context.Background(), "SECRET-TOKEN", "120")
	if err == nil || strings.Contains(err.Error(), "SECRET-TOKEN") {
		t.Fatalf("error = %v", err)
	}
}
