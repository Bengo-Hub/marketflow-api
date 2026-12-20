package gbp

import (
	"context"
	"errors"
	"strings"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/encryption"
	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/connectedaccount"
	"github.com/bengobox/marketflow-api/internal/integrations/google"
)

// The platform Google client for Business Profiles lives in ProviderSetting tenant "platform",
// provider_type "google_business", provider_name "oauth": client_id, client_secret (encrypted),
// redirect_url, and the review push settings pubsub_topic, pubsub_audience and
// pubsub_service_account. It must be a client of the Cloud project Google approved for the
// Business Profile APIs (project 8045456297).
const (
	ProviderType = "google_business"
	ProviderName = "oauth"
)

// The connection row: one google_business_location ConnectedAccount per tenant on platform
// google. external_id is the location (accounts/{a}/locations/{l}), or the Google account while
// the business still picks a location.
const (
	Platform    = "google"
	AccountType = "google_business_location"
)

// Metadata keys of the connection row.
const (
	MetaState     = "gbp_status" // needs_location or connected
	MetaAccount   = "account"    // accounts/{id}
	MetaPlaceID   = "place_id"
	MetaReviewURL = "review_url"
	MetaNotify    = "review_push" // the Google account's review push was switched on
	MetaVia       = "via"         // "marketflow" for a connect here, "ordering" for a copied one
)

// Push settings kept beside the client on the platform row.
const (
	KeyPubSubTopic          = "pubsub_topic"
	KeyPubSubAudience       = "pubsub_audience"
	KeyPubSubServiceAccount = "pubsub_service_account"
)

// LoadPlatformClient reads the platform client and its extra keys.
func LoadPlatformClient(ctx context.Context, db *ent.Client, keys *encryption.KeyProvider) (google.Client, map[string]string, error) {
	return google.LoadClient(ctx, db, keys, ProviderType, ProviderName)
}

// Store is the ConnectedAccount-backed Connections.
type Store struct {
	DB     *ent.Client
	Keys   *encryption.KeyProvider
	Tokens *google.Tokens
}

// NewStore builds the store; tokens refresh with the Business Profile client.
func NewStore(db *ent.Client, keys *encryption.KeyProvider) *Store {
	return &Store{DB: db, Keys: keys, Tokens: google.NewTokensFor(db, keys, ProviderType, ProviderName)}
}

// New is the Client over the store.
func New(db *ent.Client, keys *encryption.KeyProvider) Client {
	if db == nil || keys == nil {
		return Client{}
	}
	return Client{Conns: NewStore(db, keys)}
}

// Configured says the platform client is saved.
func (s *Store) Configured(ctx context.Context) bool {
	_, _, err := LoadPlatformClient(ctx, s.DB, s.Keys)
	return err == nil
}

// Row is the tenant's connection row (any status but revoked), nil when it has none.
func Row(ctx context.Context, db *ent.Client, tid uuid.UUID) (*ent.ConnectedAccount, error) {
	a, err := db.ConnectedAccount.Query().
		Where(connectedaccount.TenantIDEQ(tid), connectedaccount.PlatformEQ(Platform),
			connectedaccount.AccountTypeEQ(AccountType), connectedaccount.StatusNEQ("revoked")).
		Order(ent.Desc(connectedaccount.FieldUpdatedAt)).
		First(ctx)
	if ent.IsNotFound(err) {
		return nil, nil
	}
	return a, err
}

func metaString(a *ent.ConnectedAccount, k string) string {
	v, _ := a.Metadata[k].(string)
	return strings.TrimSpace(v)
}

// FromRow reads a row into a Connection. A row without a refresh token (the reference rows kept
// while ordering held the connection) is not a connection.
func FromRow(a *ent.ConnectedAccount) *Connection {
	if a == nil || a.RefreshCiphertext == "" || a.Status == "revoked" {
		return nil
	}
	c := &Connection{ID: a.ID, TenantID: a.TenantID, Account: metaString(a, MetaAccount), LocationName: a.DisplayName,
		PlaceID: metaString(a, MetaPlaceID), ReviewURL: metaString(a, MetaReviewURL), Expired: a.Status == "expired"}
	if metaString(a, MetaState) == StateConnected {
		c.Location = a.ExternalID
		if c.Account == "" {
			c.Account = AccountOf(a.ExternalID)
		}
	}
	return c
}

// Find returns the tenant's connection.
func (s *Store) Find(ctx context.Context, tid uuid.UUID) (*Connection, error) {
	a, err := Row(ctx, s.DB, tid)
	if err != nil {
		return nil, err
	}
	return FromRow(a), nil
}

// AccessToken returns a working access token for the connection's row.
func (s *Store) AccessToken(ctx context.Context, c *Connection) (string, error) {
	a, err := s.DB.ConnectedAccount.Get(ctx, c.ID)
	if err != nil {
		return "", err
	}
	tok, err := s.Tokens.AccessToken(ctx, a)
	var te *google.TokenError
	if errors.As(err, &te) && te.Revoked() || errors.Is(err, google.ErrNoRefreshToken) {
		return "", ErrReconnect
	}
	return tok, err
}
