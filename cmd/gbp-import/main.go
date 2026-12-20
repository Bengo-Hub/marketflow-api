// cmd/gbp-import copies the Google Business Profile connections from ordering-backend into
// MarketFlow once (owner, 20 December 2026: MarketFlow owns the connection; nobody reconnects).
//
// It reads ordering's service-key export (GET /api/v1/s2s/google-business/export) over the
// internal network, stores each connection on the tenant's google_business_location row under
// MarketFlow's own encryption key, saves ordering's Google client as the platform
// google_business/oauth provider when none is saved (the copied refresh tokens only refresh with
// the client they were issued to), and sends review links to auth-api's tenant record.
//
// Usage (inside the cluster, from a marketflow-api pod or a job with its env):
//
//	POSTGRES_URL=... MF_SECURITY_ENCRYPTION_KEY=... MF_CROSS_INTERNAL_SERVICE_KEY=... \
//	  gbp-import -dry-run
//	gbp-import            # writes
//
// Idempotent: a second run rewrites the same rows (one per tenant) and changes nothing else. A
// tenant MarketFlow does not know is reported and skipped. Exit code 1 when any write failed.
package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"math/rand/v2"
	"net/http"
	"os"
	"strings"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/google/uuid"
	_ "github.com/jackc/pgx/v5/stdlib"

	"github.com/bengobox/marketflow-api/internal/encryption"
	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/providersetting"
	"github.com/bengobox/marketflow-api/internal/ent/tenant"
	"github.com/bengobox/marketflow-api/internal/integrations/gbp"
	"github.com/bengobox/marketflow-api/internal/modules/integrations"
)

const defaultRedirect = "https://marketflowapi.codevertexafrica.com/api/v1/integrations/google-business/callback"

// export mirrors ordering's googlebusiness.Export.
type export struct {
	Client struct {
		ClientID     string `json:"client_id"`
		ClientSecret string `json:"client_secret"`
		RedirectURL  string `json:"redirect_url"`
	} `json:"client"`
	Connections []struct {
		TenantID     uuid.UUID `json:"tenant_id"`
		TenantSlug   string    `json:"tenant_slug"`
		AccountID    string    `json:"account_id"`
		LocationID   string    `json:"location_id"`
		PlaceID      string    `json:"place_id"`
		LocationName string    `json:"location_name"`
		Status       string    `json:"status"`
		AccessToken  string    `json:"access_token"`
		RefreshToken string    `json:"refresh_token"`
		Expiry       time.Time `json:"expiry"`
		Scope        string    `json:"scope"`
		ReviewURL    string    `json:"review_url"`
	} `json:"connections"`
	ReviewLinks []struct {
		TenantID   uuid.UUID `json:"tenant_id"`
		TenantSlug string    `json:"tenant_slug"`
		ReviewURL  string    `json:"review_url"`
	} `json:"review_links"`
	Skipped []string `json:"skipped"`
}

func main() {
	dry := flag.Bool("dry-run", false, "read and report only; write nothing")
	orderingURL := flag.String("ordering-url", envOr("MF_CROSS_ORDERING_URL", "http://ordering-backend.ordering.svc.cluster.local:4000"), "ordering-backend base URL")
	authURL := flag.String("auth-url", envOr("MF_SECURITY_AUTH_SERVICE_URL", "https://sso.codevertexafrica.com"), "auth-api base URL, for review links")
	redirect := flag.String("redirect-url", envOr("MF_GBP_REDIRECT_URL", defaultRedirect), "MarketFlow's Business Profile callback, saved with the client")
	only := flag.String("tenant", "", "optional tenant slug to import alone")
	flag.Parse()

	key := os.Getenv("MF_CROSS_INTERNAL_SERVICE_KEY")
	dbURL := os.Getenv("POSTGRES_URL")
	if key == "" || dbURL == "" {
		log.Fatal("POSTGRES_URL and MF_CROSS_INTERNAL_SERVICE_KEY are required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	exp, err := fetchExport(ctx, strings.TrimRight(*orderingURL, "/"), key)
	if err != nil {
		log.Fatalf("export not read: %v", err)
	}
	log.Printf("export: %d connections, %d pasted review links, %d skipped by ordering %v",
		len(exp.Connections), len(exp.ReviewLinks), len(exp.Skipped), exp.Skipped)

	raw, err := sql.Open("pgx", dbURL)
	if err != nil {
		log.Fatalf("open db: %v", err)
	}
	defer raw.Close()
	if err := raw.PingContext(ctx); err != nil {
		log.Fatalf("ping: %v", err)
	}
	db := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.Postgres, raw)))
	defer db.Close()
	keys := encryption.NewKeyProvider(db, os.Getenv("MF_SECURITY_ENCRYPTION_KEY"))
	if !keys.Configured(ctx) {
		log.Fatal("MarketFlow has no encryption key configured; tokens would be stored unsealed")
	}

	if err := ensureClient(ctx, db, keys, exp, *redirect, *dry); err != nil {
		log.Fatalf("platform client: %v", err)
	}

	sso := gbp.SSOLink{AuthURL: *authURL, Key: key}
	failed := 0
	for _, c := range exp.Connections {
		if *only != "" && c.TenantSlug != *only {
			continue
		}
		tid, ok := localTenant(ctx, db, c.TenantID, c.TenantSlug)
		if !ok {
			log.Printf("SKIP %s (%s): tenant not in MarketFlow", c.TenantSlug, c.TenantID)
			continue
		}
		review := gbp.NormalizeReviewLink(c.ReviewURL)
		if review == "" && c.PlaceID != "" {
			review = gbp.WriteReviewURL(c.PlaceID)
		}
		in := integrations.GBPConnectionInput{Account: c.AccountID, Location: strings.Trim(c.LocationID, "/"),
			LocationName: c.LocationName, PlaceID: c.PlaceID, ReviewURL: review, Access: c.AccessToken,
			Refresh: c.RefreshToken, Scopes: strings.Fields(c.Scope), AccessExpires: c.Expiry, Via: "ordering"}
		if !strings.Contains(in.Location, "/locations/") {
			in.Location = "" // no location chosen yet: the business picks one in MarketFlow
		}
		log.Printf("%s %s -> tenant %s, location %q (%s)", verb(*dry), c.TenantSlug, tid, in.Location, c.LocationName)
		if *dry {
			continue
		}
		if _, err := integrations.SaveGBPConnection(ctx, db, keys.Encrypt, tid, nil, in); err != nil {
			failed++
			log.Printf("FAIL %s: %v", c.TenantSlug, err)
			continue
		}
		if review != "" && c.TenantSlug != "" {
			if err := sso.Push(ctx, c.TenantSlug, review); err != nil {
				log.Printf("WARN %s: review link not sent to auth-api: %v", c.TenantSlug, err)
			}
		}
	}
	for _, l := range exp.ReviewLinks {
		if (*only != "" && l.TenantSlug != *only) || l.TenantSlug == "" {
			continue
		}
		link := gbp.NormalizeReviewLink(l.ReviewURL)
		if link == "" {
			log.Printf("SKIP %s: pasted review link is not a Google link", l.TenantSlug)
			continue
		}
		log.Printf("%s pasted review link for %s", verb(*dry), l.TenantSlug)
		if *dry {
			continue
		}
		if err := sso.Push(ctx, l.TenantSlug, link); err != nil {
			log.Printf("WARN %s: review link not sent to auth-api: %v", l.TenantSlug, err)
		}
	}
	if failed > 0 {
		log.Printf("done with %d failures", failed)
		os.Exit(1)
	}
	log.Print("done")
}

func verb(dry bool) string {
	if dry {
		return "WOULD IMPORT"
	}
	return "IMPORT"
}

func envOr(k, def string) string {
	if v := strings.TrimSpace(os.Getenv(k)); v != "" {
		return v
	}
	return def
}

// fetchExport reads the export, three tries with backoff and jitter on network errors and 5xx.
func fetchExport(ctx context.Context, base, key string) (export, error) {
	var out export
	httpc := &http.Client{Timeout: 60 * time.Second}
	var last error
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			wait := time.Duration(1<<attempt) * time.Second
			wait += time.Duration(rand.Int64N(int64(wait / 4)))
			select {
			case <-ctx.Done():
				return out, ctx.Err()
			case <-time.After(wait):
			}
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/api/v1/s2s/google-business/export", nil)
		if err != nil {
			return out, err
		}
		req.Header.Set("X-API-Key", key)
		resp, err := httpc.Do(req)
		if err != nil {
			last = err
			continue
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
		resp.Body.Close()
		if resp.StatusCode >= 500 {
			last = fmt.Errorf("ordering answered %d", resp.StatusCode)
			continue
		}
		if resp.StatusCode != http.StatusOK {
			return out, fmt.Errorf("ordering answered %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
		}
		return out, json.Unmarshal(body, &out)
	}
	return out, last
}

// localTenant finds the tenant in MarketFlow by slug first (tenant ids can drift between
// services), then by id.
func localTenant(ctx context.Context, db *ent.Client, id uuid.UUID, slug string) (uuid.UUID, bool) {
	if slug != "" {
		if t, err := db.Tenant.Query().Where(tenant.SlugEQ(slug)).Only(ctx); err == nil {
			return t.ID, true
		}
	}
	if t, err := db.Tenant.Get(ctx, id); err == nil {
		return t.ID, true
	}
	return uuid.Nil, false
}

// ensureClient saves ordering's Google client as the platform google_business/oauth provider when
// none is saved. A saved client with another id is left alone and the run stops: the copied
// refresh tokens would not refresh with it.
func ensureClient(ctx context.Context, db *ent.Client, keys *encryption.KeyProvider, exp export, redirect string, dry bool) error {
	if exp.Client.ClientID == "" || exp.Client.ClientSecret == "" {
		if len(exp.Connections) == 0 {
			return nil
		}
		return errors.New("ordering's export has no Google client; the tokens cannot be refreshed without it")
	}
	saved, _, err := gbp.LoadPlatformClient(ctx, db, keys)
	if err == nil {
		if saved.ID != exp.Client.ClientID {
			return fmt.Errorf("MarketFlow already has Google client %s, the tokens were issued to %s; save ordering's client under google_business/oauth or have the businesses reconnect", saved.ID, exp.Client.ClientID)
		}
		log.Printf("platform client %s already saved", saved.ID)
		return nil
	}
	log.Printf("%s platform client %s with redirect %s", verb(dry), exp.Client.ClientID, redirect)
	if dry {
		return nil
	}
	for k, v := range map[string]string{"client_id": exp.Client.ClientID, "client_secret": exp.Client.ClientSecret, "redirect_url": redirect} {
		if err := putSetting(ctx, db, keys, k, v, k == "client_secret"); err != nil {
			return err
		}
	}
	return nil
}

func putSetting(ctx context.Context, db *ent.Client, keys *encryption.KeyProvider, k, raw string, secret bool) error {
	v, encrypted := keys.SealSecret(ctx, k, raw, secret)
	if secret && !encrypted {
		return fmt.Errorf("%s could not be encrypted", k)
	}
	existing, err := db.ProviderSetting.Query().Where(providersetting.TenantIDEQ("platform"),
		providersetting.ProviderTypeEQ(gbp.ProviderType), providersetting.ProviderNameEQ(gbp.ProviderName),
		providersetting.KeyEQ(k)).Only(ctx)
	switch {
	case ent.IsNotFound(err):
		return db.ProviderSetting.Create().SetTenantID("platform").SetProviderType(gbp.ProviderType).
			SetProviderName(gbp.ProviderName).SetEnvironment("production").SetKey(k).SetValue(v).
			SetIsSecret(secret || encryption.IsSecret(k)).SetIsEncrypted(encrypted).SetIsActive(true).
			SetStatus("active").Exec(ctx)
	case err != nil:
		return err
	default:
		return db.ProviderSetting.UpdateOne(existing).SetValue(v).SetIsSecret(secret || encryption.IsSecret(k)).
			SetIsEncrypted(encrypted).SetIsActive(true).SetStatus("active").Exec(ctx)
	}
}
