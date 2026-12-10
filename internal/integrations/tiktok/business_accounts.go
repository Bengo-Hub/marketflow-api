package tiktok

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	entsql "entgo.io/ent/dialect/sql"

	"github.com/bengobox/marketflow-api/internal/encryption"
	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/connectedaccount"
	"github.com/bengobox/marketflow-api/internal/ent/providersetting"
)

// A TikTok business account connected through the API for Business (the Accounts API) so its
// video comments reach the inbox. It is separate from the posting connection (tiktok_creator,
// Login Kit) and from TikTok ads (tiktok_ads): TikTok grants each to a different app product.
//
// Nothing here runs until the platform owner saves the provider tiktok_accounts/oauth with the
// account holder authorization URL TikTok shows once the Accounts API access is granted. Until
// then the authorize route answers awaiting_tiktok_approval and the comment worker finds no
// accounts.
const (
	// BusinessProviderType and BusinessProviderName hold the platform settings of the connection.
	BusinessProviderType = "tiktok_accounts"
	BusinessProviderName = "oauth"
	// AccountBusiness is the ConnectedAccount type; its external id is the open_id (business_id).
	AccountBusiness = "tiktok_business"
)

// ErrBusinessNotConfigured means the Accounts API connection is not set up yet (TikTok has not
// granted the access, or the authorization URL has not been saved).
var ErrBusinessNotConfigured = errors.New("tiktok business accounts not configured (auth_url, app_id, app_secret and redirect_url)")

// BusinessApp is the API for Business app as the Accounts API connection uses it.
type BusinessApp struct {
	AuthURL     string // the account holder authorization URL from the TikTok developer portal
	AppID       string
	Secret      string
	RedirectURL string
}

// LoadBusinessApp reads tiktok_accounts/oauth. app_id and app_secret fall back to the TikTok
// ads app (tiktok_ads/ads), which is the same API for Business app when one app holds both
// products.
func LoadBusinessApp(ctx context.Context, db *ent.Client, keys *encryption.KeyProvider) (BusinessApp, error) {
	own, err := platformSettings(ctx, db, keys, BusinessProviderType, BusinessProviderName)
	if err != nil {
		return BusinessApp{}, err
	}
	a := BusinessApp{AuthURL: own["auth_url"], AppID: own["app_id"], Secret: own["app_secret"], RedirectURL: own["redirect_url"]}
	if a.AuthURL == "" {
		return BusinessApp{}, ErrBusinessNotConfigured
	}
	if a.AppID == "" || a.Secret == "" {
		ads, err := platformSettings(ctx, db, keys, "tiktok_ads", "ads")
		if err != nil {
			return BusinessApp{}, err
		}
		if a.AppID == "" {
			a.AppID = ads["app_id"]
		}
		if a.Secret == "" {
			a.Secret = ads["app_secret"]
		}
	}
	if a.RedirectURL == "" {
		a.RedirectURL = redirectFrom(a.AuthURL)
	}
	if a.AppID == "" || a.Secret == "" || a.RedirectURL == "" {
		return BusinessApp{}, ErrBusinessNotConfigured
	}
	return a, nil
}

// redirectFrom reads redirect_uri out of the authorization URL TikTok generated.
func redirectFrom(authURL string) string {
	u, err := url.Parse(authURL)
	if err != nil {
		return ""
	}
	return u.Query().Get("redirect_uri")
}

// BusinessAuthCodeURL is the authorization URL with our signed state (TikTok's portal URL
// carries a placeholder state) and our redirect.
func BusinessAuthCodeURL(a BusinessApp, state string) (string, error) {
	u, err := url.Parse(a.AuthURL)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return "", fmt.Errorf("tiktok business auth_url is not an https URL")
	}
	q := u.Query()
	q.Set("state", state)
	if a.RedirectURL != "" {
		q.Set("redirect_uri", a.RedirectURL)
	}
	u.RawQuery = q.Encode()
	return u.String(), nil
}

// platformSettings reads one platform provider's active keys, decrypting secrets.
func platformSettings(ctx context.Context, db *ent.Client, keys *encryption.KeyProvider, ptype, pname string) (map[string]string, error) {
	rows, err := db.ProviderSetting.Query().
		Where(
			providersetting.TenantIDEQ("platform"),
			providersetting.ProviderTypeEQ(ptype),
			providersetting.ProviderNameEQ(pname),
			providersetting.IsActiveEQ(true),
		).
		All(ctx)
	if err != nil {
		return nil, err
	}
	out := make(map[string]string, len(rows))
	for _, r := range rows {
		v := r.Value
		if r.IsSecret || r.IsEncrypted {
			if keys == nil {
				return nil, fmt.Errorf("%s: no encryption key to read %s", ptype, r.Key)
			}
			if v, err = keys.SettingValue(ctx, db, r); err != nil {
				return nil, fmt.Errorf("%s: decrypt %s: %w", ptype, r.Key, err)
			}
		}
		out[r.Key] = strings.TrimSpace(v)
	}
	return out, nil
}

// BusinessTokens hands out working access tokens for tiktok_business accounts. The access token
// lasts a day and the refresh token a year; a revoked grant marks the row expired so the
// integrations card asks for a reconnect.
type BusinessTokens struct {
	DB     *ent.Client
	Keys   *encryption.KeyProvider
	Client *AccountsClient
	App    func(ctx context.Context) (BusinessApp, error)
	Now    func() time.Time
}

// NewBusinessTokens reads the app from the provider settings store on each refresh, so a rotated
// secret takes effect without a restart.
func NewBusinessTokens(db *ent.Client, keys *encryption.KeyProvider) *BusinessTokens {
	return &BusinessTokens{DB: db, Keys: keys, Client: NewAccountsClient(), Now: time.Now,
		App: func(ctx context.Context) (BusinessApp, error) { return LoadBusinessApp(ctx, db, keys) }}
}

func (t *BusinessTokens) now() time.Time {
	if t.Now != nil {
		return t.Now()
	}
	return time.Now()
}

// AccessToken returns the stored token while it has more than refreshMargin left, else a new one.
func (t *BusinessTokens) AccessToken(ctx context.Context, acc *ent.ConnectedAccount) (string, error) {
	if acc.TokenCiphertext != "" && AccessExpiry(acc).After(t.now().Add(refreshMargin)) {
		if tok, err := t.Keys.Decrypt(ctx, acc.TokenCiphertext); err == nil && tok != "" {
			return tok, nil
		}
	}
	return t.Refresh(ctx, acc)
}

// Refresh renews the access token and stores it with the (possibly rotated) refresh token.
func (t *BusinessTokens) Refresh(ctx context.Context, acc *ent.ConnectedAccount) (string, error) {
	if acc.RefreshCiphertext == "" {
		return "", ErrNoRefreshToken
	}
	refresh, err := t.Keys.Decrypt(ctx, acc.RefreshCiphertext)
	if err != nil || refresh == "" {
		return "", fmt.Errorf("tiktok refresh token unreadable: %w", err)
	}
	app, err := t.App(ctx)
	if err != nil {
		return "", err
	}
	tok, err := t.Client.RefreshToken(ctx, app.AppID, app.Secret, refresh)
	if err != nil {
		var ae *AccountsError
		if errors.As(err, &ae) && ae.Revoked() {
			if uerr := t.DB.ConnectedAccount.UpdateOneID(acc.ID).
				Where(connectedaccount.StatusEQ("active")).
				SetStatus("expired").Exec(ctx); uerr != nil && !ent.IsNotFound(uerr) {
				return "", errors.Join(err, uerr)
			}
		}
		return "", err
	}
	sealed, err := t.Keys.Encrypt(ctx, tok.Access)
	if err != nil {
		return tok.Access, nil // works now; the next call refreshes again
	}
	now := t.now()
	md := map[string]string{MetaAccessExpiresAt: now.Add(tok.ExpiresIn).UTC().Format(time.RFC3339)}
	if tok.RefreshExpires > 0 {
		md[MetaRefreshExpiresAt] = now.Add(tok.RefreshExpires).UTC().Format(time.RFC3339)
	}
	patch, _ := json.Marshal(md)
	value := entsql.ExprFunc(func(b *entsql.Builder) {
		b.WriteString("(COALESCE(" + connectedaccount.FieldMetadata + ", '{}'::jsonb) || ")
		b.Arg(string(patch))
		b.WriteString("::jsonb)")
	})
	upd := t.DB.ConnectedAccount.UpdateOneID(acc.ID).
		SetTokenCiphertext(sealed).
		Modify(func(u *entsql.UpdateBuilder) { u.Set(connectedaccount.FieldMetadata, value) })
	if tok.Refresh != "" && tok.Refresh != refresh {
		if sealedRefresh, err := t.Keys.Encrypt(ctx, tok.Refresh); err == nil {
			upd = upd.SetRefreshCiphertext(sealedRefresh)
		}
	}
	_ = upd.Exec(ctx) // a failed save only costs a refresh on the next call
	return tok.Access, nil
}
