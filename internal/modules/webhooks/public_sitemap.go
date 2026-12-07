package webhooks

import (
	"context"
	"net/http"
	"time"

	sharedcache "github.com/Bengo-Hub/cache"
	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/funnel"
	"github.com/bengobox/marketflow-api/internal/ent/tenant"
	"github.com/bengobox/marketflow-api/internal/httpapi"
	tenantmod "github.com/bengobox/marketflow-api/internal/modules/tenant"
)

// sitemapProfileLimit caps the listing at what one sitemap file may hold (50,000 URLs).
const sitemapProfileLimit = 50000

// sitemapProfilesTTL keeps the listing in Redis; search engines read a sitemap at most a few
// times a day, so a new page showing up a quarter of an hour late costs nothing.
const sitemapProfilesTTL = 15 * time.Minute

const sitemapProfilesCacheKey = "marketflow:public:sitemap-profiles"

// SitemapProfile is one public profile page for the sitemap.
type SitemapProfile struct {
	Slug      string    `json:"slug"`
	UpdatedAt time.Time `json:"updated_at"`
}

// ListSitemapProfiles godoc
// @Summary Public profile pages for the sitemap
// @Description Slugs and last change of every active business with a MarketFlow public page
// @Description (Forever distributors only; other businesses' /p links go to their own site).
// @Tags Public
// @Produce json
// @Success 200 {object} map[string]interface{}
// @Router /public/sitemap/profiles [get]
func (h *PublicHandler) ListSitemapProfiles(w http.ResponseWriter, r *http.Request) {
	profiles, err := sharedcache.GetOrSet(r.Context(), h.cache, sitemapProfilesCacheKey, sitemapProfilesTTL,
		func(ctx context.Context) ([]SitemapProfile, error) { return h.sitemapProfiles(ctx) })
	if err != nil {
		httpapi.Error(w, http.StatusInternalServerError, "sitemap_failed", "could not list public pages", nil)
		return
	}
	httpapi.JSON(w, http.StatusOK, map[string]any{"profiles": profiles})
}

// sitemapProfiles reads only the two columns the sitemap needs, newest change first so the cap,
// if ever reached, keeps the pages most worth recrawling.
func (h *PublicHandler) sitemapProfiles(ctx context.Context) ([]SitemapProfile, error) {
	rows, err := h.entClient.Tenant.Query().
		Where(tenant.StatusEQ("active"), tenant.BusinessTypeEQ(tenantmod.BusinessTypeFLP), tenant.SlugNEQ("")).
		Order(ent.Desc(tenant.FieldUpdatedAt)).
		Limit(sitemapProfileLimit).
		Select(tenant.FieldSlug, tenant.FieldUpdatedAt).
		All(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]SitemapProfile, 0, len(rows))
	for _, t := range rows {
		out = append(out, SitemapProfile{Slug: t.Slug, UpdatedAt: t.UpdatedAt})
	}
	return out, nil
}

// sitemapFunnelsCacheKey keeps the funnel listing apart from the profiles: one failing read never
// empties the other.
const sitemapFunnelsCacheKey = "marketflow:public:sitemap-funnels"

// SitemapFunnel is one published funnel page (/f/{slug}) for the sitemap.
type SitemapFunnel struct {
	Slug      string    `json:"slug"`
	UpdatedAt time.Time `json:"updated_at"`
}

// ListSitemapFunnels godoc
// @Summary Published funnel pages for the sitemap
// @Description Slugs and last change of every published funnel of an active business, so the
// @Description platform's sitemap (and Search Console through it) covers every tenant's landing pages.
// @Tags Public
// @Produce json
// @Success 200 {object} map[string]interface{}
// @Router /public/sitemap/funnels [get]
func (h *PublicHandler) ListSitemapFunnels(w http.ResponseWriter, r *http.Request) {
	pages, err := sharedcache.GetOrSet(r.Context(), h.cache, sitemapFunnelsCacheKey, sitemapProfilesTTL,
		func(ctx context.Context) ([]SitemapFunnel, error) { return h.sitemapFunnels(ctx) })
	if err != nil {
		httpapi.Error(w, http.StatusInternalServerError, "sitemap_failed", "could not list public pages", nil)
		return
	}
	httpapi.JSON(w, http.StatusOK, map[string]any{"funnels": pages})
}

// sitemapFunnels lists published funnels of active businesses, newest change first.
func (h *PublicHandler) sitemapFunnels(ctx context.Context) ([]SitemapFunnel, error) {
	rows, err := h.entClient.Funnel.Query().
		Where(funnel.StatusEQ("published"), funnel.SlugNEQ(""), funnel.HasTenantWith(tenant.StatusEQ("active"))).
		Order(ent.Desc(funnel.FieldUpdatedAt)).
		Limit(sitemapProfileLimit).
		Select(funnel.FieldSlug, funnel.FieldUpdatedAt).
		All(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]SitemapFunnel, 0, len(rows))
	for _, f := range rows {
		out = append(out, SitemapFunnel{Slug: f.Slug, UpdatedAt: f.UpdatedAt})
	}
	return out, nil
}
