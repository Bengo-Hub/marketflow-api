package tiktok

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// The TikTok API for Business "TikTok Accounts" product (the Accounts API): an owned TikTok
// business account's organic videos and their comments. It needs the app's Accounts API access
// (applied for 2026-12-10; the access form is required since 2026-03-20), so MarketFlow keeps it
// off until the platform provider tiktok_accounts carries the account holder authorization URL
// TikTok shows in the app's Basic Information once access is granted.
//
// Shapes follow TikTok's v1.3 business endpoints (read 2026-12-10 from TikTok's portal index and
// the bububa/tiktok-business SDK v1.6.1): business_id is the open_id the token endpoint returns,
// the token is sent in the Access-Token header, and every answer is {code, message, data}.

// AccountsBaseURL is the API for Business host; a variable so tests point it at a stub.
var AccountsBaseURL = "https://business-api.tiktok.com/open_api/v1.3"

// MaxCommentReply is TikTok's longest reply to a comment, in characters.
const MaxCommentReply = 150

// AccountsClient calls the Accounts API.
type AccountsClient struct {
	BaseURL string
	HTTP    *http.Client
}

// NewAccountsClient builds a client with a 20 s timeout per call.
func NewAccountsClient() *AccountsClient {
	return &AccountsClient{BaseURL: AccountsBaseURL, HTTP: &http.Client{Timeout: 20 * time.Second}}
}

// AccountToken is a TikTok account holder's grant.
type AccountToken struct {
	Access         string
	Refresh        string
	ExpiresIn      time.Duration
	RefreshExpires time.Duration
	OpenID         string // the business_id of every Accounts API call
	Scope          string // as TikTok sent it (names or ids), kept for the record
}

// AccountsError is TikTok's own error answer (code != 0).
type AccountsError struct {
	Code    int
	Message string
}

func (e *AccountsError) Error() string { return fmt.Sprintf("tiktok %d: %s", e.Code, e.Message) }

// Revoked reports an answer that means the grant is gone, so the account must be connected again.
func (e *AccountsError) Revoked() bool {
	m := strings.ToLower(e.Message)
	return e.Code == 40105 || e.Code == 40102 || strings.Contains(m, "refresh token") && (strings.Contains(m, "invalid") || strings.Contains(m, "expired"))
}

// ExchangeCode trades the auth_code TikTok sent to the redirect for the account holder's tokens.
func (c *AccountsClient) ExchangeCode(ctx context.Context, appID, secret, code, redirectURL string) (AccountToken, error) {
	return c.token(ctx, "/tt_user/oauth2/token/", map[string]string{
		"client_id": appID, "client_secret": secret, "grant_type": "authorization_code",
		"auth_code": code, "redirect_uri": redirectURL,
	})
}

// RefreshToken renews the access token (it lasts a day; the refresh token a year).
func (c *AccountsClient) RefreshToken(ctx context.Context, appID, secret, refresh string) (AccountToken, error) {
	return c.token(ctx, "/tt_user/oauth2/refresh_token/", map[string]string{
		"client_id": appID, "client_secret": secret, "grant_type": "refresh_token", "refresh_token": refresh,
	})
}

func (c *AccountsClient) token(ctx context.Context, path string, body map[string]string) (AccountToken, error) {
	var data struct {
		AccessToken           string          `json:"access_token"`
		RefreshToken          string          `json:"refresh_token"`
		ExpiresIn             int64           `json:"expires_in"`
		RefreshTokenExpiresIn int64           `json:"refresh_token_expires_in"`
		OpenID                string          `json:"open_id"`
		Scope                 json.RawMessage `json:"scope"`
	}
	if err := c.do(ctx, http.MethodPost, path, nil, body, "", &data); err != nil {
		return AccountToken{}, err
	}
	if data.AccessToken == "" || data.OpenID == "" {
		return AccountToken{}, errors.New("tiktok token: no access_token or open_id in the answer")
	}
	return AccountToken{Access: data.AccessToken, Refresh: data.RefreshToken, ExpiresIn: time.Duration(data.ExpiresIn) * time.Second,
		RefreshExpires: time.Duration(data.RefreshTokenExpiresIn) * time.Second, OpenID: data.OpenID, Scope: scopeText(data.Scope)}, nil
}

// scopeText keeps the scope whether TikTok sends a string or a list of names or ids.
func scopeText(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var list []any
	if json.Unmarshal(raw, &list) == nil {
		parts := make([]string, 0, len(list))
		for _, v := range list {
			parts = append(parts, strings.TrimSpace(fmt.Sprint(v)))
		}
		return strings.Join(parts, ",")
	}
	return ""
}

// AccountProfile names the connected account on the integrations page.
type AccountProfile struct {
	Username    string
	DisplayName string
	AvatarURL   string
}

// Profile reads the account's name and picture (GET /business/get/).
func (c *AccountsClient) Profile(ctx context.Context, token, businessID string) (AccountProfile, error) {
	fields, _ := json.Marshal([]string{"username", "display_name", "profile_image"})
	var data struct {
		Username     string `json:"username"`
		DisplayName  string `json:"display_name"`
		ProfileImage string `json:"profile_image"`
	}
	if err := c.do(ctx, http.MethodGet, "/business/get/", url.Values{"business_id": {businessID}, "fields": {string(fields)}}, nil, token, &data); err != nil {
		return AccountProfile{}, err
	}
	return AccountProfile{Username: data.Username, DisplayName: data.DisplayName, AvatarURL: data.ProfileImage}, nil
}

// AccountVideo is one organic video of the account.
type AccountVideo struct {
	ID        string
	Caption   string
	CreatedAt time.Time
	Comments  int64
}

// ListVideos reads the account's newest videos, one page (TikTok sends at most 20).
func (c *AccountsClient) ListVideos(ctx context.Context, token, businessID string, maxCount int) ([]AccountVideo, error) {
	if maxCount < 1 || maxCount > 20 {
		maxCount = 20
	}
	fields, _ := json.Marshal([]string{"item_id", "create_time", "caption", "comments"})
	q := url.Values{"business_id": {businessID}, "fields": {string(fields)}, "max_count": {strconv.Itoa(maxCount)}}
	var data struct {
		Videos []struct {
			ItemID     string `json:"item_id"`
			Caption    string `json:"caption"`
			CreateTime int64  `json:"create_time"`
			Comments   int64  `json:"comments"`
		} `json:"videos"`
	}
	if err := c.do(ctx, http.MethodGet, "/business/video/list/", q, nil, token, &data); err != nil {
		return nil, err
	}
	out := make([]AccountVideo, 0, len(data.Videos))
	for _, v := range data.Videos {
		out = append(out, AccountVideo{ID: v.ItemID, Caption: v.Caption, CreatedAt: time.Unix(v.CreateTime, 0).UTC(), Comments: v.Comments})
	}
	return out, nil
}

// AccountComment is one comment (or reply) on an owned video.
type AccountComment struct {
	ID          string
	VideoID     string
	ParentID    string
	Text        string
	Username    string
	DisplayName string
	UserID      string // unique_identifier, else user_id
	Owner       bool   // written by the account itself
	Hidden      bool
	CreatedAt   time.Time
}

// commentWire is TikTok's comment object.
type commentWire struct {
	CommentID        string `json:"comment_id"`
	VideoID          string `json:"video_id"`
	ParentCommentID  string `json:"parent_comment_id"`
	Text             string `json:"text"`
	Username         string `json:"username"`
	DisplayName      string `json:"display_name"`
	UniqueIdentifier string `json:"unique_identifier"`
	UserID           string `json:"user_id"`
	Owner            bool   `json:"owner"`
	Status           string `json:"status"`
	CreateTime       int64  `json:"create_time"`
}

func (w commentWire) comment() AccountComment {
	uid := w.UniqueIdentifier
	if uid == "" {
		uid = w.UserID
	}
	return AccountComment{ID: w.CommentID, VideoID: w.VideoID, ParentID: w.ParentCommentID, Text: w.Text, Username: w.Username,
		DisplayName: w.DisplayName, UserID: uid, Owner: w.Owner, Hidden: strings.EqualFold(w.Status, "HIDDEN"),
		CreatedAt: time.Unix(w.CreateTime, 0).UTC()}
}

// ListComments reads one page of a video's comments, newest first, and the cursor of the next
// page ("" when there is none).
func (c *AccountsClient) ListComments(ctx context.Context, token, businessID, videoID, cursor string) ([]AccountComment, string, error) {
	q := url.Values{"business_id": {businessID}, "video_id": {videoID}, "sort_field": {"create_time"}, "sort_type": {"desc"},
		"max_count": {"30"}, "status": {"ALL"}}
	if cursor != "" {
		q.Set("cursor", cursor)
	}
	var data struct {
		Comments []commentWire `json:"comments"`
		Cursor   int64         `json:"cursor"`
		HasMore  bool          `json:"has_more"`
	}
	if err := c.do(ctx, http.MethodGet, "/business/comment/list/", q, nil, token, &data); err != nil {
		return nil, "", err
	}
	out := make([]AccountComment, 0, len(data.Comments))
	for _, w := range data.Comments {
		out = append(out, w.comment())
	}
	next := ""
	if data.HasMore {
		next = strconv.FormatInt(data.Cursor, 10)
	}
	return out, next, nil
}

// ReplyToComment answers a comment publicly and returns the reply's comment id.
func (c *AccountsClient) ReplyToComment(ctx context.Context, token, businessID, videoID, commentID, text string) (string, error) {
	if len([]rune(text)) > MaxCommentReply {
		return "", fmt.Errorf("tiktok reply: at most %d characters", MaxCommentReply)
	}
	var data commentWire
	if err := c.do(ctx, http.MethodPost, "/business/comment/reply/create/", nil, map[string]string{
		"business_id": businessID, "video_id": videoID, "comment_id": commentID, "text": text,
	}, token, &data); err != nil {
		return "", err
	}
	return data.CommentID, nil
}

// HideComment hides (or shows again) a comment on an owned video.
func (c *AccountsClient) HideComment(ctx context.Context, token, businessID, videoID, commentID string, hide bool) error {
	action := "HIDE"
	if !hide {
		action = "UNHIDE"
	}
	return c.do(ctx, http.MethodPost, "/business/comment/hide/", nil, map[string]string{
		"business_id": businessID, "video_id": videoID, "comment_id": commentID, "action": action,
	}, token, nil)
}

// DeleteComment deletes a comment on an owned video.
func (c *AccountsClient) DeleteComment(ctx context.Context, token, businessID, commentID string) error {
	return c.do(ctx, http.MethodPost, "/business/comment/delete/", nil, map[string]string{
		"business_id": businessID, "comment_id": commentID,
	}, token, nil)
}

// do sends one call and decodes data into out (nil skips it).
func (c *AccountsClient) do(ctx context.Context, method, path string, q url.Values, body any, token string, out any) error {
	u := strings.TrimRight(c.BaseURL, "/") + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, rd)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Access-Token", token)
	}
	hc := c.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	var env struct {
		Code    int             `json:"code"`
		Message string          `json:"message"`
		Data    json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return fmt.Errorf("tiktok %s: HTTP %d, unreadable answer", path, resp.StatusCode)
	}
	if env.Code != 0 {
		return &AccountsError{Code: env.Code, Message: env.Message}
	}
	if resp.StatusCode >= 300 {
		return fmt.Errorf("tiktok %s: HTTP %d", path, resp.StatusCode)
	}
	if out == nil || len(env.Data) == 0 || string(env.Data) == "null" {
		return nil
	}
	return json.Unmarshal(env.Data, out)
}
