package google

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// A YouTube channel's description and keywords, for the presence profile (growth plan Phase 7).
// Checked on channels.update, 2026-12-08: part=brandingSettings writes country, defaultLanguage,
// description, keywords, trackingAnalyticsAccountId and unsubscribedTrailer of
// brandingSettings.channel, and overwrites every one of them, so a value left out is cleared
// (defaultLanguage falls back to "en"). The title cannot change. So ChannelBranding is read first
// and the whole part is sent back with only the changed fields. The connection's
// youtube.force-ssl scope allows it; a read costs 1 quota unit and an update 50.

// ChannelBranding is brandingSettings.channel as YouTube returns it. Unknown keys are kept in
// Extra so an update sends back every writable field YouTube gave us.
type ChannelBranding struct {
	Description string
	Keywords    string
	Extra       map[string]any
}

// GetChannelBranding reads the channel's brandingSettings.channel.
func GetChannelBranding(ctx context.Context, hc *http.Client, base, token, channelID string) (ChannelBranding, error) {
	if token == "" || channelID == "" {
		return ChannelBranding{}, fmt.Errorf("youtube channel: a token and a channel id are needed")
	}
	var out struct {
		Items []struct {
			BrandingSettings struct {
				Channel map[string]any `json:"channel"`
			} `json:"brandingSettings"`
		} `json:"items"`
	}
	q := url.Values{"part": {"brandingSettings"}, "id": {channelID}}
	if err := ytCall(ctx, hc, http.MethodGet, strings.TrimSuffix(base, "/")+"/channels?"+q.Encode(), token, nil, &out); err != nil {
		return ChannelBranding{}, err
	}
	if len(out.Items) == 0 {
		return ChannelBranding{}, fmt.Errorf("youtube channel: %s not found", channelID)
	}
	ch := out.Items[0].BrandingSettings.Channel
	b := ChannelBranding{Extra: map[string]any{}}
	for k, v := range ch {
		switch k {
		case "description":
			b.Description, _ = v.(string)
		case "keywords":
			b.Keywords, _ = v.(string)
		case "title":
			// read only: never sent back
		default:
			b.Extra[k] = v
		}
	}
	return b, nil
}

// UpdateChannelBranding sends the whole brandingSettings.channel part back: b's description and
// keywords with every other field read before (b.Extra), so nothing is cleared.
func UpdateChannelBranding(ctx context.Context, hc *http.Client, base, token, channelID string, b ChannelBranding) error {
	if token == "" || channelID == "" {
		return fmt.Errorf("youtube channel: a token and a channel id are needed")
	}
	ch := map[string]any{}
	for k, v := range b.Extra {
		ch[k] = v
	}
	ch["description"], ch["keywords"] = b.Description, b.Keywords
	body := map[string]any{"id": channelID, "brandingSettings": map[string]any{"channel": ch}}
	return ytCall(ctx, hc, http.MethodPut, strings.TrimSuffix(base, "/")+"/channels?part=brandingSettings", token, body, nil)
}

// ytCall is one Data API call; an answer of 300 or more is an error with Google's status.
func ytCall(ctx context.Context, hc *http.Client, method, u, token string, body, out any) error {
	if hc == nil {
		hc = http.DefaultClient
	}
	var payload io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return err
		}
		payload = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, payload)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode >= 300 {
		return &YouTubeError{Status: resp.StatusCode, Message: strings.TrimSpace(string(raw[:min(len(raw), 200)]))}
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(raw, out)
}

// YouTubeError is an answer the Data API refused or failed.
type YouTubeError struct {
	Status  int
	Message string
}

func (e *YouTubeError) Error() string { return fmt.Sprintf("youtube %d: %s", e.Status, e.Message) }

// Retryable is a busy or failing server; a refusal (quota, permission) is final.
func (e *YouTubeError) Retryable() bool {
	return e.Status == http.StatusTooManyRequests || e.Status >= 500
}
