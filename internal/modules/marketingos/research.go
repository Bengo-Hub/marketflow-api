package marketingos

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/bengobox/marketflow-api/internal/httpapi"
	"github.com/bengobox/marketflow-api/internal/modules/tenant/metastore"
	"github.com/bengobox/marketflow-api/internal/platform/reqid"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"
)

// ResearchWinner is one competitor ad from the weekly scan, for the owner to look at. Competitor
// text is deliberately absent: only its shape, how long it ran and, for a top winner, its decide
// tags.
type ResearchWinner struct {
	Advertiser   string      `json:"advertiser"`
	Format       string      `json:"format"`
	DaysShown    int         `json:"total_days_shown"`
	StillRunning bool        `json:"still_running"`
	Link         string      `json:"link,omitempty"`
	Tags         *WinnerTags `json:"tags,omitempty"`
}

// ResearchCompetitor is one entry of the owner's competitor list and what the scan last found.
type ResearchCompetitor struct {
	Query   string           `json:"query"`
	ReadAt  string           `json:"read_at,omitempty"`
	Winners []ResearchWinner `json:"winners"`
	// Domain is the website searched for the name; DomainSet marks one the owner confirmed.
	Domain    string `json:"domain,omitempty"`
	DomainSet bool   `json:"domain_set,omitempty"`
	// Region is where the ads were looked for: the business's own country, or "anywhere" after
	// an empty answer there.
	Region string `json:"region,omitempty"`
	// Error is why this week's search failed; Pending means it was not searched yet.
	Error   string `json:"error,omitempty"`
	Pending bool   `json:"pending,omitempty"`
}

// CompetitorDomainsKey is tenant metadata {competitor name: website} the owner confirmed or
// corrected; the weekly scan searches those instead of looking names up.
const CompetitorDomainsKey = "competitor_domains"

// transparencyHost is the only host a winner may link to. The provider's other links carry its
// own API paths, which are not for owners.
const transparencyHost = "adstransparency.google.com"

// marketResearch reads the scan summary the weekly job keeps in the tenant's metadata.
func marketResearch(meta map[string]any) []ResearchCompetitor {
	out := []ResearchCompetitor{}
	owner, _ := meta[CompetitorDomainsKey].(map[string]any)
	for _, c := range ReadScan(meta).Competitors {
		rc := ResearchCompetitor{Query: c.Query, ReadAt: c.ReadAt, Winners: []ResearchWinner{},
			Domain: c.Domain, Region: c.Region, Error: c.Error, Pending: c.Pending}
		for k, v := range owner {
			if d, _ := v.(string); d != "" && strings.EqualFold(k, c.Query) {
				rc.Domain, rc.DomainSet = d, true
			}
		}
		for _, w := range c.Winners {
			rw := ResearchWinner{Advertiser: w.Advertiser, Format: w.Format, DaysShown: w.DaysShown, StillRunning: w.StillRunning, Tags: w.Tags}
			if u, err := url.Parse(w.DetailsLink); err == nil && u.Scheme == "https" && u.Host == transparencyHost {
				rw.Link = w.DetailsLink
			}
			rc.Winners = append(rc.Winners, rw)
		}
		out = append(out, rc)
	}
	// A name added since the last scan shows as waiting instead of missing.
	for _, q := range Competitors(meta) {
		if !slices.ContainsFunc(out, func(c ResearchCompetitor) bool { return strings.EqualFold(c.Query, q) }) {
			out = append(out, ResearchCompetitor{Query: q, Winners: []ResearchWinner{}, Pending: true})
		}
	}
	return out
}

// Research is everything the research page shows.
type Research struct {
	Competitors []ResearchCompetitor `json:"competitors"`
	// Summary is the scan's own line about its tagged winners.
	Summary string `json:"summary"`
	// Suggestions is the onboarding market search, nil when it never ran.
	Suggestions *MarketSuggestions `json:"suggestions"`
	// Plays are what the business can try next and how the tried ones did, best first (plays.go).
	Plays []Play `json:"plays"`
	// Quota is what is left of the month's searches, nil when it cannot be read.
	Quota *ScanQuota `json:"quota"`
}

// MarketResearch returns what the weekly scan found for this tenant.
func (s *Service) MarketResearch(ctx context.Context, tenantID uuid.UUID) (Research, error) {
	t, err := s.db.Tenant.Get(ctx, tenantID)
	if err != nil {
		return Research{}, err
	}
	meta := EffectiveMeta(t)
	out := Research{Competitors: marketResearch(meta), Summary: marketSignals(meta).Summary,
		Suggestions: readMarketSuggestions(t.Metadata), Plays: ReadPlays(t.Metadata)}
	if out.Plays == nil {
		out.Plays = []Play{}
	}
	return out, nil
}

// ScanQuotaUse is one monthly budget as marketflow-ai counts it.
type ScanQuotaUse struct {
	PlatformUsed  int `json:"platform_used"`
	PlatformLimit int `json:"platform_limit"`
	TenantUsed    int `json:"tenant_used"`
	TenantLimit   int `json:"tenant_limit"`
	TenantLeft    int `json:"tenant_left"`
}

// ScanQuota is this month's competitor search budget and ad-details budget for one tenant.
type ScanQuota struct {
	Month   string       `json:"month"`
	Scan    ScanQuotaUse `json:"scan"`
	Details ScanQuotaUse `json:"details"`
}

// ScanQuotaReader reads a tenant's scan budget from marketflow-ai (no search is made). The budget
// grows with the number of competitors it follows.
type ScanQuotaReader func(ctx context.Context, tenantID uuid.UUID, competitors int) (*ScanQuota, error)

// NewScanQuotaReader returns nil when marketflow-ai is not configured.
func NewScanQuotaReader(aiURL, key string) ScanQuotaReader {
	if aiURL == "" || key == "" {
		return nil
	}
	hc := reqid.Client(5 * time.Second)
	base := strings.TrimSuffix(aiURL, "/") + "/api/v1/internal/adintel/quota?tenant_id="
	return func(ctx context.Context, tenantID uuid.UUID, competitors int) (*ScanQuota, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("%s%s&competitors=%d", base, tenantID, competitors), nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("X-API-Key", key)
		resp, err := hc.Do(req)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("scan quota: status %d", resp.StatusCode)
		}
		var q ScanQuota
		if err := json.NewDecoder(io.LimitReader(resp.Body, 8<<10)).Decode(&q); err != nil {
			return nil, err
		}
		return &q, nil
	}
}

// PutCompetitorDomain handles PUT /api/v1/tenant/market-research/domain {name, domain}: the owner
// confirms or corrects the website the weekly scan searches for a competitor. An empty domain
// clears it, so the name is looked up again.
func (h *Handler) PutCompetitorDomain(w http.ResponseWriter, r *http.Request) {
	tid, ok := tenantOf(w, r)
	if !ok {
		return
	}
	var req struct {
		Name   string `json:"name"`
		Domain string `json:"domain"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4<<10)).Decode(&req); err != nil || strings.TrimSpace(req.Name) == "" {
		httpapi.Error(w, http.StatusBadRequest, "invalid_body", "name is required", nil)
		return
	}
	domain, err := cleanDomain(req.Domain)
	if err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_domain", err.Error(), nil)
		return
	}
	t, err := h.svc.db.Tenant.Get(r.Context(), tid)
	if err != nil {
		h.fail(w, err)
		return
	}
	domains := map[string]any{}
	if cur, ok := t.Metadata[CompetitorDomainsKey].(map[string]any); ok {
		for k, v := range cur {
			if !strings.EqualFold(k, req.Name) {
				domains[k] = v
			}
		}
	}
	if domain != "" {
		domains[strings.TrimSpace(req.Name)] = domain
	}
	if len(domains) > 50 {
		httpapi.Error(w, http.StatusBadRequest, "too_many", "at most 50 competitor websites", nil)
		return
	}
	if err := metastore.SetKeys(r.Context(), h.svc.db, tid, map[string]any{CompetitorDomainsKey: domains}); err != nil {
		h.fail(w, err)
		return
	}
	httpapi.JSON(w, http.StatusOK, map[string]any{"name": req.Name, "domain": domain})
}

// PlaySwitch turns one play on or off.
type PlaySwitch struct {
	On *bool `json:"on"`
}

// PutPlay handles PUT /api/v1/tenant/market-research/plays/{id}: off keeps the writers from using
// the play until the owner turns it on again, on puts a closed play back on the list.
// @Summary Turn a research play on or off
// @Tags MarketingOS
// @Accept json
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param id path string true "Play id, for example question.pain"
// @Param request body PlaySwitch true "Switch"
// @Success 200 {object} map[string][]Play
// @Failure 400 {object} httpapi.ErrorResponse
// @Failure 404 {object} httpapi.ErrorResponse
// @Security bearerAuth
// @Router /tenant/market-research/plays/{id} [put]
func (h *Handler) PutPlay(w http.ResponseWriter, r *http.Request) {
	tid, ok := tenantOf(w, r)
	if !ok {
		return
	}
	var req PlaySwitch
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<10)).Decode(&req); err != nil || req.On == nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_body", "on must be true or false", nil)
		return
	}
	err := SetPlay(r.Context(), h.svc.db, tid, chi.URLParam(r, "id"), *req.On, time.Now())
	if errors.Is(err, ErrPlayNotFound) {
		httpapi.Error(w, http.StatusNotFound, "play_not_found", "this play is no longer on the list", nil)
		return
	}
	if err != nil {
		h.fail(w, err)
		return
	}
	t, err := h.svc.db.Tenant.Get(r.Context(), tid)
	if err != nil {
		h.fail(w, err)
		return
	}
	httpapi.JSON(w, http.StatusOK, map[string][]Play{"plays": ReadPlays(t.Metadata)})
}

// cleanDomain turns "https://www.zoho.com/one/" or "zoho.com" into "zoho.com"; "" stays "".
func cleanDomain(s string) (string, error) {
	s = strings.ToLower(strings.TrimSpace(s))
	if s == "" {
		return "", nil
	}
	if !strings.Contains(s, "://") {
		s = "https://" + s
	}
	u, err := url.Parse(s)
	if err != nil || u.Hostname() == "" || !strings.Contains(u.Hostname(), ".") {
		return "", fmt.Errorf("enter a website such as example.com")
	}
	return strings.TrimPrefix(u.Hostname(), "www."), nil
}

// GetResearch handles GET /api/v1/tenant/market-research.
// @Summary What the weekly competitor scan found
// @Tags MarketingOS
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Success 200 {object} Research
// @Security bearerAuth
// @Router /tenant/market-research [get]
func (h *Handler) GetResearch(w http.ResponseWriter, r *http.Request) {
	tid, ok := tenantOf(w, r)
	if !ok {
		return
	}
	out, err := h.svc.MarketResearch(r.Context(), tid)
	if err != nil {
		h.fail(w, err)
		return
	}
	// Quota left this month is extra: when marketflow-ai cannot be read the page still loads.
	if h.ScanQuota != nil {
		qctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
		if q, err := h.ScanQuota(qctx, tid, len(out.Competitors)); err == nil {
			out.Quota = q
		} else {
			h.logger.Debug("scan quota unavailable", zap.Error(err))
		}
		cancel()
	}
	httpapi.JSON(w, http.StatusOK, out)
}
