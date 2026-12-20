package gbp

import (
	"context"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// New Google reviews reach MarketFlow as Pub/Sub pushes (webhooks over polling). When a business
// picks its location, its Google account is told to post new and updated reviews to the platform
// topic; a push subscription on that topic calls the public push route with a Google-signed OIDC
// token, which PushVerifier checks.

// The review event. The outbox publishes on "<aggregate>.<event>", so a new or changed Google
// review goes out on marketflow.gbp_review.received, inside the worker stream's marketflow.>
// binding. It carries ids only; the worker's consumer reads the reviews through the connection.
const (
	ReviewAggregate     = "marketflow.gbp_review"
	ReviewReceivedEvent = "received"
	ReviewReceivedTopic = ReviewAggregate + "." + ReviewReceivedEvent
)

// Notification is the JSON Google puts in the Pub/Sub message data.
type Notification struct {
	Type     string `json:"type"`     // NEW_REVIEW, UPDATED_REVIEW, ...
	Location string `json:"location"` // accounts/{a}/locations/{l}
	Review   string `json:"review"`   // accounts/{a}/locations/{l}/reviews/{r}
}

// IsReview says the notification is a review on its own location.
func (n Notification) IsReview() bool {
	if n.Type != "NEW_REVIEW" && n.Type != "UPDATED_REVIEW" {
		return false
	}
	loc := strings.Trim(n.Location, "/")
	return loc != "" && strings.HasPrefix(strings.Trim(n.Review, "/"), loc+"/reviews/")
}

// PushEnvelope is the body Pub/Sub posts.
type PushEnvelope struct {
	Message struct {
		Data      string `json:"data"`
		MessageID string `json:"messageId"`
	} `json:"message"`
	Subscription string `json:"subscription"`
}

// DecodePushData turns the base64 message data into a Notification.
func DecodePushData(data string) (Notification, error) {
	raw, err := base64.StdEncoding.DecodeString(data)
	if err != nil {
		return Notification{}, fmt.Errorf("decode data: %w", err)
	}
	var n Notification
	if err := json.Unmarshal(raw, &n); err != nil {
		return Notification{}, fmt.Errorf("parse data: %w", err)
	}
	return n, nil
}

const googleCertsURL = "https://www.googleapis.com/oauth2/v3/certs"

// PushVerifier checks the OIDC token on each push: signed by Google, for our endpoint (audience)
// and issued for the push subscription's service account.
type PushVerifier struct {
	CertsURL string
	HTTP     *http.Client

	mu      sync.Mutex
	keys    map[string]*rsa.PublicKey
	fetched time.Time
}

type pushClaims struct {
	Email         string `json:"email"`
	EmailVerified bool   `json:"email_verified"`
	jwt.RegisteredClaims
}

// Verify checks a bearer token against the audience and service account.
func (v *PushVerifier) Verify(ctx context.Context, bearer, audience, serviceAccount string) error {
	if strings.TrimSpace(audience) == "" || strings.TrimSpace(serviceAccount) == "" {
		return errors.New("review push is not set up")
	}
	var claims pushClaims
	_, err := jwt.ParseWithClaims(bearer, &claims, func(t *jwt.Token) (any, error) {
		kid, _ := t.Header["kid"].(string)
		return v.key(ctx, kid)
	}, jwt.WithValidMethods([]string{"RS256"}), jwt.WithAudience(audience), jwt.WithExpirationRequired(),
		jwt.WithLeeway(30*time.Second))
	if err != nil {
		return err
	}
	if claims.Issuer != "accounts.google.com" && claims.Issuer != "https://accounts.google.com" {
		return errors.New("token not issued by google")
	}
	if !claims.EmailVerified || !strings.EqualFold(claims.Email, serviceAccount) {
		return errors.New("token not issued for the push service account")
	}
	return nil
}

// key returns Google's key for kid; an unknown kid refetches the set at most once a minute.
func (v *PushVerifier) key(ctx context.Context, kid string) (*rsa.PublicKey, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if k, ok := v.keys[kid]; ok && time.Since(v.fetched) < 6*time.Hour {
		return k, nil
	}
	if v.keys != nil && time.Since(v.fetched) < time.Minute {
		if k, ok := v.keys[kid]; ok {
			return k, nil
		}
		return nil, errors.New("unknown signing key")
	}
	keys, err := v.fetchKeys(ctx)
	if err != nil {
		return nil, err
	}
	v.keys, v.fetched = keys, time.Now()
	if k, ok := keys[kid]; ok {
		return k, nil
	}
	return nil, errors.New("unknown signing key")
}

func (v *PushVerifier) fetchKeys(ctx context.Context) (map[string]*rsa.PublicKey, error) {
	u := v.CertsURL
	if u == "" {
		u = googleCertsURL
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	hc := v.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: 5 * time.Second}
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch google keys: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("fetch google keys: status %d", resp.StatusCode)
	}
	var set struct {
		Keys []struct {
			Kid, Kty, N, E string
		} `json:"keys"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&set); err != nil {
		return nil, fmt.Errorf("parse google keys: %w", err)
	}
	keys := make(map[string]*rsa.PublicKey, len(set.Keys))
	for _, k := range set.Keys {
		if k.Kty != "RSA" {
			continue
		}
		n, errN := base64.RawURLEncoding.DecodeString(k.N)
		e, errE := base64.RawURLEncoding.DecodeString(k.E)
		if errN != nil || errE != nil {
			continue
		}
		keys[k.Kid] = &rsa.PublicKey{N: new(big.Int).SetBytes(n), E: int(new(big.Int).SetBytes(e).Int64())}
	}
	return keys, nil
}
