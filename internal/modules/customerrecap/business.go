package customerrecap

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"sync"
	"time"

	sharedcache "github.com/Bengo-Hub/cache"
	"github.com/Bengo-Hub/httpware/recap"
	"github.com/google/uuid"
	"go.uber.org/zap"
)

// Business is the tenant's whole year across the sources (each one's business recap, asked over
// S2S), for the owner's combined page in MarketFlow. Unlike a customer's year, a source that
// cannot answer just now is named in missing instead of failing the page, and that answer is not
// kept, so the next read asks again. Nil when no source has anything for the year.
func (s *Service) Business(ctx context.Context, tenantID uuid.UUID, year int) (*recap.Recap, error) {
	key := fmt.Sprintf("mf:business-recap:v1:%s:%d", tenantID, year)
	got, err := sharedcache.GetOrSetTTL(ctx, s.Cache, key, func(ctx context.Context) (cached, time.Duration, error) {
		r, ttl, err := s.composeBusiness(ctx, tenantID, year)
		return cached{Recap: r}, ttl, err
	})
	return got.Recap, err
}

// businessTTL keeps a running year as long as the sources' own refresh cooldown, so a refresh in
// POS shows here soon after; a finished year a day.
const (
	businessTTL      = 15 * time.Minute
	businessFinalTTL = 24 * time.Hour
)

func (s *Service) composeBusiness(ctx context.Context, tenantID uuid.UUID, year int) (*recap.Recap, time.Duration, error) {
	type result struct {
		r   *recap.Recap
		err error
	}
	results := make([]result, len(s.Sources))
	q := url.Values{"year": {strconv.Itoa(year)}}
	var wg sync.WaitGroup
	for i, src := range s.Sources {
		wg.Add(1)
		go func(i int, src Source) {
			defer wg.Done()
			r, err := s.fetchRoute(ctx, src, tenantID, "business", q)
			results[i] = result{r, err}
		}(i, src)
	}
	wg.Wait()

	var parts []recap.Recap
	var missing []recap.MissingSource
	degraded := false
	for i, res := range results {
		name := s.Sources[i].Name
		switch {
		case errors.Is(res.err, errNotServed):
			// An older deploy without the route: named, but not a failure, so the page is kept.
			missing = append(missing, recap.MissingSource{Source: name, Reason: "unavailable"})
		case res.err != nil:
			s.log().Warn("business recap source failed", zap.String("source", name), zap.String("tenant_id", tenantID.String()), zap.Error(res.err))
			missing = append(missing, recap.MissingSource{Source: name, Reason: "unavailable"})
			degraded = true
		case res.r != nil && len(res.r.Cards) > 0:
			parts = append(parts, *res.r)
		}
	}
	ttl := businessTTL
	if degraded {
		ttl = 0 // not kept: ask the sources again on the next read
	}
	if len(parts) == 0 {
		if degraded {
			return nil, 0, errors.New("business recap: no source could answer")
		}
		return nil, ttl, nil
	}
	merged, err := recap.Merge(parts, missing)
	if err != nil {
		return nil, 0, err
	}
	if merged.Final && !degraded {
		ttl = businessFinalTTL
	}
	return &merged, ttl, nil
}
