// Package customerrecap is a customer's Year in Review with a business: what they bought from it
// that year, composed from the services that hold their sales (pos-api and ordering-backend, each
// asked over S2S by CRM contact id), plus the signed link that opens it and the reach decorator
// that hands those links to a notifications-api broadcast. It also composes the business's whole
// year from the same sources for the owner's combined page (business.go).
//
// Nothing is stored. Each source computes its part on request; MarketFlow merges them and keeps
// the result in Redis for a while (a finished year a day, a running one an hour).
package customerrecap

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	sharedcache "github.com/Bengo-Hub/cache"
	"github.com/Bengo-Hub/httpware/recap"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/contact"
	"github.com/bengobox/marketflow-api/internal/modules/contacts"
	"github.com/bengobox/marketflow-api/internal/platform/shareddefaults"
	"github.com/bengobox/marketflow-api/internal/platform/signedlink"
)

const (
	linkDomain     = "marketflow/customer-recap/v1"
	linkPayloadLen = 16 + 2 // contact id, year
	sourceTimeout  = 8 * time.Second
	maxBody        = 1 << 20
	// reachParallel bounds the recaps composed at once for one reach page.
	reachParallel = 6
)

var (
	// ErrLink is a link that is malformed, forged, expired, or whose contact is gone.
	ErrLink = signedlink.ErrLink
	// ErrNoRecap is a contact with nothing to show for the year.
	ErrNoRecap = errors.New("there is no year in review for this link")
	// ErrNoLinks is a service without the signing key, so no link can be made.
	ErrNoLinks = errors.New("year in review links are not configured")
)

// Source is a service that serves a customer's part of the year.
type Source struct {
	Name    string // pos, ordering
	BaseURL string
}

// Service composes customer recaps and signs their links.
type Service struct {
	DB         *ent.Client
	Cache      *sharedcache.Aside // nil (or Redis down) computes every time
	Sources    []Source
	HTTP       *http.Client
	ServiceKey string
	Links      *signedlink.Signer
	PortalURL  string
	Log        *zap.Logger
	now        func() time.Time
}

// NewLinks builds the link signer; nil without a key.
func NewLinks(key []byte) *signedlink.Signer {
	return signedlink.New(key, linkDomain, linkPayloadLen)
}

func (s *Service) clock() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

func (s *Service) log() *zap.Logger {
	if s.Log == nil {
		return zap.NewNop()
	}
	return s.Log
}

// linkExpiry keeps a year's link open through the season and the quarter after it.
func linkExpiry(year int) time.Time { return time.Date(year+1, time.April, 1, 0, 0, 0, 0, time.UTC) }

// Token signs a contact's link for a year.
func (s *Service) Token(contactID uuid.UUID, year int) (string, error) {
	if s.Links == nil {
		return "", ErrNoLinks
	}
	p := make([]byte, 0, linkPayloadLen)
	p = append(p, contactID[:]...)
	p = binary.BigEndian.AppendUint16(p, uint16(year))
	return s.Links.Sign(p, linkExpiry(year)), nil
}

// URL is the contact's public page for the year, /r/{token} on the portal.
func (s *Service) URL(contactID uuid.UUID, year int) (string, error) {
	tok, err := s.Token(contactID, year)
	if err != nil {
		return "", err
	}
	return strings.TrimRight(s.PortalURL, "/") + "/r/" + tok, nil
}

func (s *Service) open(token string) (uuid.UUID, int, error) {
	if s.Links == nil {
		return uuid.Nil, 0, ErrLink
	}
	p, err := s.Links.Open(token)
	if err != nil {
		return uuid.Nil, 0, ErrLink
	}
	id, _ := uuid.FromBytes(p[:16])
	return id, int(binary.BigEndian.Uint16(p[16:])), nil
}

type cached struct {
	Recap *recap.Recap `json:"recap"`
}

// Compose is the contact's year across the sources, nil when no source has anything for them.
// It fails when a source that serves recaps could not answer, so a customer is never sent a
// year with half of it missing.
func (s *Service) Compose(ctx context.Context, tenantID, contactID uuid.UUID, year int) (*recap.Recap, error) {
	// GetOrSetTTL computes without a cache too, and never keeps a failure.
	key := fmt.Sprintf("mf:customer-recap:v1:%s:%s:%d", tenantID, contactID, year)
	got, err := sharedcache.GetOrSetTTL(ctx, s.Cache, key, func(ctx context.Context) (cached, time.Duration, error) {
		r, ttl, err := s.compose(ctx, tenantID, contactID, year)
		return cached{Recap: r}, ttl, err
	})
	return got.Recap, err
}

func (s *Service) compose(ctx context.Context, tenantID, contactID uuid.UUID, year int) (*recap.Recap, time.Duration, error) {
	type result struct {
		r   *recap.Recap
		err error
	}
	results := make([]result, len(s.Sources))
	var wg sync.WaitGroup
	for i, src := range s.Sources {
		wg.Add(1)
		go func(i int, src Source) {
			defer wg.Done()
			r, err := s.fetch(ctx, src, tenantID, contactID, year)
			results[i] = result{r, err}
		}(i, src)
	}
	wg.Wait()

	var parts []recap.Recap
	var missing []recap.MissingSource
	for i, res := range results {
		switch {
		case errors.Is(res.err, errNotServed):
			missing = append(missing, recap.MissingSource{Source: s.Sources[i].Name, Reason: "unavailable"})
		case res.err != nil:
			return nil, 0, fmt.Errorf("%s: %w", s.Sources[i].Name, res.err)
		case res.r != nil && len(res.r.Cards) > 0:
			parts = append(parts, *res.r)
		}
	}
	ttl := time.Hour
	if len(parts) == 0 {
		return nil, ttl, nil
	}
	merged, err := recap.Merge(parts, missing)
	if err != nil {
		return nil, 0, err
	}
	if merged.Final {
		ttl = 24 * time.Hour
	}
	return &merged, ttl, nil
}

// errNotServed is a source without the customer recap route (an older deploy): left out and
// named in missing, not a failure.
var errNotServed = errors.New("customer recap not served")

func (s *Service) fetch(ctx context.Context, src Source, tenantID, contactID uuid.UUID, year int) (*recap.Recap, error) {
	return s.fetchRoute(ctx, src, tenantID, "customer", url.Values{"crm_contact_id": {contactID.String()}, "year": {strconv.Itoa(year)}})
}

// fetchRoute asks one source for a recap on its /{tenant}/s2s/recap/{route} route.
func (s *Service) fetchRoute(ctx context.Context, src Source, tenantID uuid.UUID, route string, q url.Values) (*recap.Recap, error) {
	if src.BaseURL == "" {
		return nil, errNotServed
	}
	ctx, cancel := context.WithTimeout(ctx, sourceTimeout)
	defer cancel()
	u := strings.TrimRight(src.BaseURL, "/") + "/api/v1/" + tenantID.String() + "/s2s/recap/" + route + "?" + q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-API-Key", s.ServiceKey)
	hc := s.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: sourceTimeout}
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
		var r recap.Recap
		if err := json.NewDecoder(io.LimitReader(resp.Body, maxBody)).Decode(&r); err != nil {
			return nil, fmt.Errorf("decode: %w", err)
		}
		return &r, nil
	case http.StatusNoContent:
		// Fewer visits than the tenant's minimum, or the year is not open yet.
		return nil, nil
	case http.StatusNotFound, http.StatusMethodNotAllowed:
		return nil, errNotServed
	default:
		return nil, fmt.Errorf("status %d", resp.StatusCode)
	}
}

// Business is who the page is from: the tenant's name, and its logo and colour from the profile.
type Business struct {
	Name         string `json:"name"`
	Slug         string `json:"slug"`
	LogoURL      string `json:"logo_url,omitempty"`
	PrimaryColor string `json:"primary_color,omitempty"`
}

// Public is what a customer's link shows.
type Public struct {
	Business  Business     `json:"business"`
	FirstName string       `json:"first_name,omitempty"`
	Recap     *recap.Recap `json:"recap" swaggertype:"object"`
}

// erased is a contact stripped after the person asked to be forgotten.
func erased(c *ent.Contact) bool {
	return c.FirstName != nil && *c.FirstName == contacts.ErasedName && c.Email == nil && c.Phone == nil
}

// Open reads a customer's link: the business, their first name and their year.
func (s *Service) Open(ctx context.Context, token string) (*Public, error) {
	id, year, err := s.open(token)
	if err != nil {
		return nil, err
	}
	c, err := s.DB.Contact.Query().Where(contact.ID(id)).Only(ctx)
	if err != nil || erased(c) {
		return nil, ErrLink
	}
	t, err := s.DB.Tenant.Get(ctx, c.TenantID)
	if err != nil {
		return nil, ErrLink
	}
	r, err := s.Compose(ctx, c.TenantID, c.ID, year)
	if err != nil {
		return nil, err
	}
	if r == nil {
		return nil, ErrNoRecap
	}
	out := &Public{Business: Business{Name: t.Name, Slug: t.Slug}, Recap: r}
	if c.FirstName != nil {
		out.FirstName = *c.FirstName
	}
	if l := shareddefaults.Str(t, "logo_url"); strings.HasPrefix(l, "https://") {
		out.Business.LogoURL = l
	}
	if col := shareddefaults.Str(t, "brand_primary_color"); hexColour(col) {
		out.Business.PrimaryColor = col
	}
	return out, nil
}

func hexColour(s string) bool {
	if len(s) != 4 && len(s) != 7 || s[0] != '#' {
		return false
	}
	for _, r := range s[1:] {
		if !strings.ContainsRune("0123456789abcdefABCDEF", r) {
			return false
		}
	}
	return true
}

// ReachDecorator serves contacts' reach with recap_year: only the contacts who have a year to
// show, each with their link, and recap_filter so notifications-api knows the list was narrowed.
// A source that could not answer fails the page, so the broadcast engine tries it again later
// instead of skipping those customers for good.
func (s *Service) ReachDecorator() contacts.ReachDecorator {
	return func(ctx context.Context, tenantID uuid.UUID, q url.Values, rows []*ent.Contact) (*contacts.ReachDecoration, error) {
		raw := strings.TrimSpace(q.Get("recap_year"))
		if raw == "" {
			return nil, nil
		}
		year, err := strconv.Atoi(raw)
		if err != nil || year < 2000 || year > 9999 {
			return nil, fmt.Errorf("recap_year %q is not a year", raw)
		}
		if s.Links == nil {
			return nil, ErrNoLinks
		}
		type res struct {
			ok  bool
			err error
		}
		results := make([]res, len(rows))
		sem := make(chan struct{}, reachParallel)
		var wg sync.WaitGroup
		for i, c := range rows {
			wg.Add(1)
			sem <- struct{}{}
			go func(i int, c *ent.Contact) {
				defer wg.Done()
				defer func() { <-sem }()
				r, err := s.Compose(ctx, tenantID, c.ID, year)
				results[i] = res{ok: r != nil && len(r.Cards) > 0, err: err}
			}(i, c)
		}
		wg.Wait()

		dec := &contacts.ReachDecoration{Extra: map[uuid.UUID]map[string]any{}, Flags: map[string]any{"recap_filter": true}}
		for i, c := range rows {
			if results[i].err != nil {
				return nil, results[i].err
			}
			if !results[i].ok {
				continue
			}
			link, err := s.URL(c.ID, year)
			if err != nil {
				return nil, err
			}
			dec.Keep = append(dec.Keep, c)
			dec.Extra[c.ID] = map[string]any{"link": link}
		}
		s.log().Info("customer recap reach page", zap.String("tenant_id", tenantID.String()),
			zap.Int("year", year), zap.Int("contacts", len(rows)), zap.Int("with_recap", len(dec.Keep)))
		return dec, nil
	}
}

// SeasonYear is the year customer sends promote at now, if they are open: the platform's recap
// defaults (RECAP_DEFAULTS over the built-in ones), the same season as the in-app launchers.
// December promotes its own year, January the one just ended.
func SeasonYear(now time.Time) (int, bool) {
	s, _ := recap.PlatformDefaults() // a bad RECAP_DEFAULTS keeps the built-in defaults
	return s.LauncherYear(now)
}
