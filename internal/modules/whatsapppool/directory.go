package whatsapppool

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/tenant"
	"github.com/bengobox/marketflow-api/internal/flp"
	"github.com/bengobox/marketflow-api/internal/platform/reqid"
)

const (
	directoryTTL   = 10 * time.Minute
	directoryRetry = time.Minute // after auth-api could not be read
	reachPageSize  = 500
	reachMaxPages  = 40
	// authUseCase is what auth-api calls the businesses MarketFlow holds as flp.BusinessType.
	authUseCase = "fbo"
)

// account is what auth-api, which owns people's names, knows about a business.
type account struct {
	Name   string
	People []string
}

// Directory lists the Forever businesses with every name a customer may know them by. It is kept
// for a few minutes, since each unknown message reads it.
type Directory struct {
	DB *ent.Client
	// Accounts reads the names auth-api holds, by business id.
	Accounts func(ctx context.Context) (map[uuid.UUID]account, error)
	Log      *zap.Logger

	mu       sync.Mutex
	list     []candidate
	accounts map[uuid.UUID]account
	until    time.Time
}

// all returns the businesses, active ones only. When auth-api cannot be read the last names known
// are used, so a customer can still be matched.
func (d *Directory) all(ctx context.Context) ([]candidate, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if time.Now().Before(d.until) {
		return d.list, nil
	}
	rows, err := d.DB.Tenant.Query().
		Where(tenant.BusinessTypeEqualFold(flp.BusinessType), tenant.StatusEQ("active")).
		Order(ent.Asc(tenant.FieldName)).
		Select(tenant.FieldID, tenant.FieldName, tenant.FieldSlug).All(ctx)
	if err != nil {
		return nil, err
	}
	ttl := directoryTTL
	if d.Accounts != nil {
		if got, err := d.Accounts(ctx); err == nil {
			d.accounts = got
		} else {
			d.Log.Warn("shared number: owner names not refreshed", zap.Error(err))
			ttl = directoryRetry
		}
	}
	list := make([]candidate, 0, len(rows))
	for _, t := range rows {
		a := d.accounts[t.ID]
		list = append(list, candidate{id: t.ID, slug: t.Slug, names: []string{t.Name, a.Name}, people: a.People})
	}
	d.list, d.until = list, time.Now().Add(ttl)
	return list, nil
}

// AuthAccounts reads the Forever businesses and who runs them from auth-api (service key).
func AuthAccounts(authURL, serviceKey string) func(ctx context.Context) (map[uuid.UUID]account, error) {
	hc := reqid.Client(10 * time.Second)
	base := strings.TrimSuffix(authURL, "/") + "/api/v1/s2s/tenants/reach?"
	return func(ctx context.Context) (map[uuid.UUID]account, error) {
		out := map[uuid.UUID]account{}
		after := ""
		for range reachMaxPages {
			q := url.Values{"use_case": {authUseCase}, "limit": {fmt.Sprint(reachPageSize)}}
			if after != "" {
				q.Set("after", after)
			}
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+q.Encode(), nil)
			if err != nil {
				return nil, err
			}
			req.Header.Set("X-API-Key", serviceKey)
			var page struct {
				Data []struct {
					TenantID     uuid.UUID `json:"tenant_id"`
					BusinessName string    `json:"business_name"`
					People       []string  `json:"people"`
				} `json:"data"`
				Next string `json:"next"`
			}
			if err := getJSON(hc, req, &page); err != nil {
				return nil, err
			}
			for _, t := range page.Data {
				out[t.TenantID] = account{Name: t.BusinessName, People: t.People}
			}
			if page.Next == "" {
				return out, nil
			}
			after = page.Next
		}
		return out, nil
	}
}

func getJSON(hc *http.Client, req *http.Request, into any) error {
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("auth-api answered %d", resp.StatusCode)
	}
	return json.NewDecoder(resp.Body).Decode(into)
}
