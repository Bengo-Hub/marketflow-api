package presence

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/integrations/google"
	"github.com/bengobox/marketflow-api/internal/integrations/meta"
)

// Target is one place the business appears: a connected account, or its Business Profile.
type Target struct {
	Key        string `json:"key"`
	Platform   string `json:"platform"`
	Name       string `json:"name"`
	ExternalID string `json:"external_id,omitempty"`
	CheckURL   string `json:"check_url,omitempty"`
	EditURL    string `json:"edit_url,omitempty"`
	// Account is the connected account; nil for the Business Profile (the gbp client reads its own row).
	Account *ent.ConnectedAccount `json:"-"`
}

// Remote reads and writes one platform's profile. Read answers normal values (Normal) by field.
type Remote interface {
	Read(ctx context.Context, tid uuid.UUID, tg Target) (map[string]string, error)
	Write(ctx context.Context, tid uuid.UUID, tg Target, want Desired, fields []string) error
}

// FacebookRemote uses the Meta client with the Page's own token.
type FacebookRemote struct {
	Graph   *meta.Client
	Decrypt func(ctx context.Context, ciphertext string) (string, error)
}

func (f *FacebookRemote) token(ctx context.Context, tg Target) (string, error) {
	if tg.Account == nil || f.Graph == nil || f.Decrypt == nil {
		return "", fmt.Errorf("facebook: not configured")
	}
	tok, err := f.Decrypt(ctx, tg.Account.TokenCiphertext)
	if err != nil || tok == "" {
		return "", fmt.Errorf("facebook: connect Facebook again")
	}
	return tok, nil
}

// Read reads the Page's fields.
func (f *FacebookRemote) Read(ctx context.Context, _ uuid.UUID, tg Target) (map[string]string, error) {
	tok, err := f.token(ctx, tg)
	if err != nil {
		return nil, err
	}
	info, err := f.Graph.GetPageInfo(ctx, tok, tg.ExternalID)
	if err != nil {
		return nil, err
	}
	return map[string]string{"about": Normal("about", info.About), "description": Normal("description", info.Description),
		"website": Normal("website", info.Website), "phone": Normal("phone", info.Phone), "hours": FacebookHoursText(info.Hours)}, nil
}

// Write writes the chosen fields in one call.
func (f *FacebookRemote) Write(ctx context.Context, _ uuid.UUID, tg Target, want Desired, fields []string) error {
	tok, err := f.token(ctx, tg)
	if err != nil {
		return err
	}
	var u meta.PageUpdate
	for _, k := range fields {
		v, ok := want.Raw[k]
		if !ok {
			continue
		}
		switch k {
		case "about":
			u.About = &v
		case "description":
			u.Description = &v
		case "website":
			u.Website = &v
		case "phone":
			u.Phone = &v
		case "hours":
			u.Hours = FacebookHours(want.Hours)
		}
	}
	return f.Graph.UpdatePageInfo(ctx, tok, tg.ExternalID, u)
}

// YouTubeRemote uses the channel branding calls with the channel's Google token.
type YouTubeRemote struct {
	Base  string
	HTTP  *http.Client
	Token func(ctx context.Context, acc *ent.ConnectedAccount) (string, error)
}

func (y *YouTubeRemote) client() (string, *http.Client) {
	base, hc := y.Base, y.HTTP
	if base == "" {
		base = google.YouTubeAPIBase
	}
	if hc == nil {
		hc = &http.Client{Timeout: 20 * time.Second}
	}
	return base, hc
}

func (y *YouTubeRemote) token(ctx context.Context, tg Target) (string, error) {
	if tg.Account == nil || y.Token == nil {
		return "", fmt.Errorf("youtube: not configured")
	}
	return y.Token(ctx, tg.Account)
}

// Read reads the channel's description and keywords (1 quota unit).
func (y *YouTubeRemote) Read(ctx context.Context, _ uuid.UUID, tg Target) (map[string]string, error) {
	tok, err := y.token(ctx, tg)
	if err != nil {
		return nil, err
	}
	base, hc := y.client()
	b, err := google.GetChannelBranding(ctx, hc, base, tok, tg.ExternalID)
	if err != nil {
		return nil, err
	}
	return map[string]string{"description": Normal("description", b.Description), "keywords": Normal("keywords", b.Keywords)}, nil
}

// Write reads the whole part again and sends it back with the chosen fields changed (50 units).
func (y *YouTubeRemote) Write(ctx context.Context, _ uuid.UUID, tg Target, want Desired, fields []string) error {
	tok, err := y.token(ctx, tg)
	if err != nil {
		return err
	}
	base, hc := y.client()
	b, err := google.GetChannelBranding(ctx, hc, base, tok, tg.ExternalID)
	if err != nil {
		return err
	}
	for _, k := range fields {
		if v, ok := want.Raw[k]; ok && k == "description" {
			b.Description = v
		} else if ok && k == "keywords" {
			b.Keywords = v
		}
	}
	return google.UpdateChannelBranding(ctx, hc, base, tok, tg.ExternalID, b)
}

// checkLinks are where the owner sees a profile and edits it.
func checkLinks(platform, externalID, name string, md map[string]any) (check, edit string) {
	str := func(k string) string { s, _ := md[k].(string); return strings.TrimPrefix(strings.TrimSpace(s), "@") }
	switch platform {
	case Facebook:
		return "https://www.facebook.com/" + url.PathEscape(externalID), "https://www.facebook.com/" + url.PathEscape(externalID) + "/about"
	case YouTube:
		return "https://www.youtube.com/channel/" + url.PathEscape(externalID), "https://studio.youtube.com/channel/" + url.PathEscape(externalID) + "/editing/details"
	case Instagram:
		if u := strings.TrimPrefix(strings.TrimSpace(name), "@"); u != "" && !strings.ContainsAny(u, " /") {
			return "https://www.instagram.com/" + url.PathEscape(u), "https://www.instagram.com/accounts/edit/"
		}
		return "", "https://www.instagram.com/accounts/edit/"
	case TikTok:
		if u := str("username"); u != "" {
			return "https://www.tiktok.com/@" + url.PathEscape(u), "https://www.tiktok.com/@" + url.PathEscape(u)
		}
	case BusinessProfile:
		return "", "https://business.google.com/"
	}
	return "", ""
}
