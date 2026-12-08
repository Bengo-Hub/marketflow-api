// Package fieldsuggest calls marketflow-ai's free field writer over the service key
// (POST /api/v1/internal/os/field-suggest). The writer adds the marketing laws and the business
// type's rules (compliance.PromptRules) to every field and checks the result against the banned
// claims, so every text MarketFlow writes this way follows them. Nothing is saved there.
package fieldsuggest

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"strings"
	"time"

	"github.com/Bengo-Hub/httpware"
	"github.com/google/uuid"
)

// Path is the writer's internal route.
const Path = "/api/v1/internal/os/field-suggest"

// Defaults: one call waits at most callTimeout; a busy or failing writer is tried attempts times
// with 1 s and 2 s waits plus up to a quarter of jitter.
const (
	callTimeout = 30 * time.Second
	attempts    = 3
)

// Client reaches the writer. A zero URL turns it off (every call answers ErrOff).
type Client struct {
	URL, Key string
	HTTP     *http.Client
	// Sleep waits between tries; tests replace it.
	Sleep func(ctx context.Context, d time.Duration)
}

// Result is a text field's text or a list field's items.
type Result struct {
	Text  string   `json:"text"`
	Items []string `json:"items"`
}

// Error is an answer the writer refused or failed.
type Error struct {
	Status int
	Body   string
}

func (e *Error) Error() string { return fmt.Sprintf("field writer %d: %s", e.Status, e.Body) }

// retryable is a busy or failing writer; a refusal (unknown field, blocked text) is final.
func (e *Error) retryable() bool { return e.Status == http.StatusTooManyRequests || e.Status >= 500 }

// ErrOff is a client with no writer configured.
var ErrOff = fmt.Errorf("the field writer is not configured")

// Suggest asks for one field for the tenant. form is data the writer reads, never instructions.
func (c *Client) Suggest(ctx context.Context, tenantID uuid.UUID, field string, form map[string]string) (Result, error) {
	if c == nil || strings.TrimSpace(c.URL) == "" || field == "" {
		return Result{}, ErrOff
	}
	body, _ := json.Marshal(map[string]any{"tenant_id": tenantID.String(), "field": field, "form": form})
	var lastErr error
	for i := 1; i <= attempts; i++ {
		out, err := c.once(ctx, body)
		if err == nil {
			return out, nil
		}
		lastErr = err
		if e, ok := err.(*Error); (ok && !e.retryable()) || ctx.Err() != nil || i == attempts {
			break
		}
		wait := time.Second << (i - 1)
		c.sleep(ctx, wait+time.Duration(rand.Int64N(int64(wait/4)+1)))
	}
	return Result{}, lastErr
}

func (c *Client) once(ctx context.Context, body []byte) (Result, error) {
	cctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(cctx, http.MethodPost, strings.TrimSuffix(c.URL, "/")+Path, bytes.NewReader(body))
	if err != nil {
		return Result{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(httpware.HeaderAPIKey, c.Key)
	hc := c.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: callTimeout + 5*time.Second}
	}
	resp, err := hc.Do(req)
	if err != nil {
		return Result{}, err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	if resp.StatusCode != http.StatusOK {
		return Result{}, &Error{Status: resp.StatusCode, Body: strings.TrimSpace(string(b[:min(len(b), 200)]))}
	}
	var out Result
	if err := json.Unmarshal(b, &out); err != nil {
		return Result{}, err
	}
	return out, nil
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
