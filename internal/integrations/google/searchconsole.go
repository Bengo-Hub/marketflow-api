package google

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Search Console (growth plan Phase 6, owner 2026-12-07). One client for the four calls MarketFlow
// makes: the properties a connection reaches, a sitemap submit, the search results (queries and
// pages that brought visitors) and a URL inspection. It needs the webmasters scope; the readonly
// scope cannot submit a sitemap. Google's Indexing API is not used: it covers only job and
// livestream pages.

// ScopeSearchConsole is the Search Console scope asked for on connect.
const ScopeSearchConsole = "https://www.googleapis.com/auth/webmasters"

// SearchConsoleBase serves both the webmasters/v3 resources and the v1 URL inspection.
const SearchConsoleBase = "https://searchconsole.googleapis.com"

// scAttempts bounds the tries for a busy or failing server (1, 2, 4 s waits with jitter between).
const scAttempts = 3

// IsWebsite says the property is a website: a domain or a URL prefix. Google also lists creator
// profiles ("sc-creator-profile:youtube.com/...") beside them.
func IsWebsite(property string) bool {
	return strings.HasPrefix(property, "sc-domain:") || strings.HasPrefix(property, "https://") || strings.HasPrefix(property, "http://")
}

// SearchConsole calls the API with one access token.
type SearchConsole struct {
	Base        string
	HTTP        *http.Client
	AccessToken string
	// Sleep waits between tries; tests replace it.
	Sleep func(ctx context.Context, d time.Duration)
}

// SCError is an answer Google refused or failed.
type SCError struct {
	Status  int
	Message string
}

func (e *SCError) Error() string { return fmt.Sprintf("search console %d: %s", e.Status, e.Message) }

// retryable is a busy or failing server; a refusal (bad property, no permission) is final.
func (e *SCError) retryable() bool { return e.Status == http.StatusTooManyRequests || e.Status >= 500 }

// SCSite is one property the connection reaches.
type SCSite struct {
	URL        string `json:"siteUrl"`
	Permission string `json:"permissionLevel"`
}

// Verified says the connection may submit sitemaps and read results (unverified users may not).
func (s SCSite) Verified() bool { return s.Permission != "" && s.Permission != "siteUnverifiedUser" }

// Sites lists the properties the token reaches.
func (c SearchConsole) Sites(ctx context.Context) ([]SCSite, error) {
	var out struct {
		Sites []SCSite `json:"siteEntry"`
	}
	if err := c.call(ctx, http.MethodGet, "/webmasters/v3/sites", nil, &out); err != nil {
		return nil, err
	}
	return out.Sites, nil
}

// SubmitSitemap asks Google to read the sitemap at feedURL for the property siteURL.
func (c SearchConsole) SubmitSitemap(ctx context.Context, siteURL, feedURL string) error {
	return c.call(ctx, http.MethodPut,
		"/webmasters/v3/sites/"+url.PathEscape(siteURL)+"/sitemaps/"+url.PathEscape(feedURL), nil, nil)
}

// SCQuery is one search results read. Dimensions are any of query, page, country, device, date.
// PagePrefix keeps only pages under that address (one tenant's pages on the platform's property).
type SCQuery struct {
	Start, End time.Time
	Dimensions []string
	PagePrefix string
	RowLimit   int // at most 25,000 per call; 0 means 1,000
	StartRow   int
}

// SCRow is one line of search results; Keys follow the query's Dimensions.
type SCRow struct {
	Keys        []string `json:"keys"`
	Clicks      float64  `json:"clicks"`
	Impressions float64  `json:"impressions"`
	CTR         float64  `json:"ctr"`
	Position    float64  `json:"position"`
}

// SearchAnalytics reads search results. A long date range costs more of Google's load quota than
// a short one, so callers read one day at a time.
func (c SearchConsole) SearchAnalytics(ctx context.Context, siteURL string, q SCQuery) ([]SCRow, error) {
	limit := q.RowLimit
	if limit <= 0 {
		limit = 1000
	}
	limit = min(limit, 25000)
	body := map[string]any{
		"startDate":  q.Start.Format("2006-01-02"),
		"endDate":    q.End.Format("2006-01-02"),
		"dimensions": q.Dimensions,
		"rowLimit":   limit,
		"startRow":   q.StartRow,
	}
	if q.PagePrefix != "" {
		body["dimensionFilterGroups"] = []map[string]any{{"filters": []map[string]any{
			{"dimension": "page", "operator": "contains", "expression": q.PagePrefix},
		}}}
	}
	var out struct {
		Rows []SCRow `json:"rows"`
	}
	if err := c.call(ctx, http.MethodPost, "/webmasters/v3/sites/"+url.PathEscape(siteURL)+"/searchAnalytics/query", body, &out); err != nil {
		return nil, err
	}
	return out.Rows, nil
}

// SCInspection is what Google knows of one address.
type SCInspection struct {
	Verdict       string // PASS, PARTIAL, FAIL, NEUTRAL
	CoverageState string // e.g. "Submitted and indexed", "Discovered - currently not indexed"
	LastCrawl     time.Time
}

// Indexed says Google holds the page in its index.
func (i SCInspection) Indexed() bool { return i.Verdict == "PASS" }

// Inspect reads the index state of pageURL in the property siteURL. Google allows 2,000 a day and
// 600 a minute per property, so callers keep a daily budget.
func (c SearchConsole) Inspect(ctx context.Context, siteURL, pageURL string) (SCInspection, error) {
	var out struct {
		Result struct {
			Index struct {
				Verdict       string    `json:"verdict"`
				CoverageState string    `json:"coverageState"`
				LastCrawlTime time.Time `json:"lastCrawlTime"`
			} `json:"indexStatusResult"`
		} `json:"inspectionResult"`
	}
	body := map[string]any{"inspectionUrl": pageURL, "siteUrl": siteURL}
	if err := c.call(ctx, http.MethodPost, "/v1/urlInspection/index:inspect", body, &out); err != nil {
		return SCInspection{}, err
	}
	ix := out.Result.Index
	return SCInspection{Verdict: ix.Verdict, CoverageState: ix.CoverageState, LastCrawl: ix.LastCrawlTime}, nil
}

// call is one request with up to scAttempts tries for a busy or failing server, waiting 1, 2, 4 s
// with up to a quarter of jitter. A refusal is returned at once.
func (c SearchConsole) call(ctx context.Context, method, path string, body, out any) error {
	for i := 1; ; i++ {
		err := c.once(ctx, method, path, body, out)
		se, ok := err.(*SCError)
		if err == nil || i == scAttempts || ctx.Err() != nil || (ok && !se.retryable()) {
			return err
		}
		wait := time.Second << (i - 1)
		c.sleep(ctx, wait+time.Duration(rand.Int64N(int64(wait/4)+1)))
	}
}

func (c SearchConsole) once(ctx context.Context, method, path string, body, out any) error {
	var payload io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		payload = bytes.NewReader(b)
	}
	base, hc := c.Base, c.HTTP
	if base == "" {
		base = SearchConsoleBase
	}
	if hc == nil {
		hc = &http.Client{Timeout: 20 * time.Second}
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimSuffix(base, "/")+path, payload)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.AccessToken)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if resp.StatusCode >= 300 {
		var ge struct {
			Error struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		_ = json.Unmarshal(data, &ge)
		msg := ge.Error.Message
		if msg == "" {
			msg = strings.TrimSpace(string(data[:min(len(data), 200)]))
		}
		return &SCError{Status: resp.StatusCode, Message: msg}
	}
	if out == nil || len(bytes.TrimSpace(data)) == 0 {
		return nil
	}
	return json.Unmarshal(data, out)
}

func (c SearchConsole) sleep(ctx context.Context, d time.Duration) {
	if c.Sleep != nil {
		c.Sleep(ctx, d)
		return
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}
