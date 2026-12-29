package compliance

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"strings"
	"time"

	"github.com/Bengo-Hub/httpware"
	"github.com/google/uuid"
)

// marketflow-ai's internal routes.
const (
	reviewPath = "/api/v1/internal/os/compliance-review"
	wordsPath  = "/api/v1/internal/os/media-words"
)

// A call waits at most its timeout; a busy or failing service is asked once more after about a
// second, since a person is waiting.
const (
	reviewTimeout = 28 * time.Second
	wordsTimeout  = 65 * time.Second
	attempts      = 2
)

// Client asks marketflow-ai over the service key.
type Client struct {
	URL, Key string
	HTTP     *http.Client
	// Sleep waits between tries; tests replace it.
	Sleep func(ctx context.Context, d time.Duration)
}

// statusError is an answer that is not 200.
type statusError struct {
	Status int
	Body   string
}

func (e *statusError) Error() string { return fmt.Sprintf("marketflow-ai %d: %s", e.Status, e.Body) }

// Review reads lines for a tenant.
func (c *Client) Review(ctx context.Context, tenantID uuid.UUID, lines []Line, offering, facts string) (Verdict, error) {
	var v Verdict
	err := c.post(ctx, reviewPath, reviewTimeout, map[string]any{"tenant_id": tenantID.String(), "lines": lines, "offering": offering, "facts": facts}, &v)
	if err == nil && v.Status != StatusPass && v.Status != StatusBlocked && v.Status != StatusQuality {
		err = fmt.Errorf("unknown verdict %q", v.Status)
	}
	return v, err
}

// Words is what a picture or video says and shows.
type Words struct {
	Lines []string `json:"lines"`
	Shows string   `json:"shows"`
}

// MediaWords reads the words one of the tenant's stored files shows.
func (c *Client) MediaWords(ctx context.Context, tenantID uuid.UUID, link string, video bool) (Words, error) {
	var out Words
	err := c.post(ctx, wordsPath, wordsTimeout, map[string]any{"tenant_id": tenantID.String(), "url": link, "video": video}, &out)
	return out, err
}

func (c *Client) post(ctx context.Context, path string, timeout time.Duration, body, out any) error {
	if c == nil || strings.TrimSpace(c.URL) == "" {
		return errors.New("marketflow-ai is not configured")
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return err
	}
	for i := 1; ; i++ {
		err = c.once(ctx, path, timeout, raw, out)
		var se *statusError
		final := err == nil || ctx.Err() != nil || i == attempts ||
			errors.Is(err, context.DeadlineExceeded) || // it had its whole time
			(errors.As(err, &se) && se.Status != http.StatusTooManyRequests && se.Status < 500)
		if final {
			return err
		}
		c.sleep(ctx, time.Second+time.Duration(rand.Int64N(int64(500*time.Millisecond))))
	}
}

func (c *Client) once(ctx context.Context, path string, timeout time.Duration, body []byte, out any) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimSuffix(c.URL, "/")+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(httpware.HeaderAPIKey, c.Key)
	hc := c.HTTP
	if hc == nil {
		hc = http.DefaultClient // the context above bounds it
	}
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<18))
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return &statusError{Status: resp.StatusCode, Body: strings.TrimSpace(string(b[:min(len(b), 200)]))}
	}
	return json.Unmarshal(b, out)
}

func (c *Client) sleep(ctx context.Context, d time.Duration) {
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
