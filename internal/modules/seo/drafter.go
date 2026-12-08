package seo

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/integrations/gbp"
)

// Drafter writes a reply to one review, in the review's own language.
type Drafter interface {
	Draft(ctx context.Context, tid uuid.UUID, rv gbp.Review) (string, error)
}

// AIDrafter is Vera's free field writer in marketflow-ai (POST /internal/os/field-suggest, field
// review_reply, language "review"), the path the ads optimiser already uses. It reads the
// business's brand context and voice and passes the same compliance checks as every draft.
type AIDrafter struct {
	URL  string // marketflow-ai base
	Key  string // INTERNAL_SERVICE_KEY
	HTTP *http.Client
}

// draftAttempts bounds the tries; draftBase is the first wait, doubling with a quarter of jitter.
const draftAttempts = 3

var draftBase = time.Second

// errDraftFinal is a refusal another try would not change (the writer's checks, a bad request).
var errDraftFinal = errors.New("the writer refused this review")

// Draft asks for one reply. A busy or unreachable writer is tried again; after draftAttempts the
// last error is returned and the review waits for a person.
func (d AIDrafter) Draft(ctx context.Context, tid uuid.UUID, rv gbp.Review) (string, error) {
	if d.URL == "" {
		return "", errors.New("no writer configured")
	}
	text := strings.TrimSpace(rv.Text)
	form := map[string]string{"stars": strconv.Itoa(rv.Stars), "reviewer": firstName(rv.AuthorName)}
	if text != "" {
		form["review_text"] = clipRunes(text, 2000)
	}
	body, _ := json.Marshal(map[string]any{"tenant_id": tid.String(), "field": "review_reply", "language": "review", "form": form})
	wait := draftBase
	var err error
	for i := 1; ; i++ {
		var out string
		out, err = d.once(ctx, body)
		if err == nil {
			return out, nil
		}
		if errors.Is(err, errDraftFinal) || i >= draftAttempts || ctx.Err() != nil {
			return "", err
		}
		select {
		case <-ctx.Done():
			return "", err
		case <-time.After(wait + time.Duration(rand.Int64N(int64(wait/4)+1))):
		}
		wait *= 2
	}
}

func (d AIDrafter) once(ctx context.Context, body []byte) (string, error) {
	cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(cctx, http.MethodPost, strings.TrimSuffix(d.URL, "/")+"/api/v1/internal/os/field-suggest", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-API-Key", d.Key)
	hc := d.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: 40 * time.Second}
	}
	resp, err := hc.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	switch {
	case resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusUnprocessableEntity:
		return "", fmt.Errorf("%w: %s", errDraftFinal, strings.TrimSpace(string(data)))
	case resp.StatusCode != http.StatusOK:
		return "", fmt.Errorf("writer answered %d", resp.StatusCode)
	}
	var out struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(data, &out); err != nil || strings.TrimSpace(out.Text) == "" {
		return "", fmt.Errorf("%w: empty reply", errDraftFinal)
	}
	return clipRunes(strings.TrimSpace(out.Text), maxReply), nil
}

// maxReply keeps a reply inside Google's 4,096 bytes even at 4 bytes a character.
const maxReply = 1000

// firstName is the reviewer's first name, the only part a reply greets.
func firstName(s string) string {
	if f := strings.Fields(s); len(f) > 0 {
		return clipRunes(f[0], 40)
	}
	return ""
}
