package webhooks

import (
	"context"
	"net/http"
	"time"

	sharedcache "github.com/Bengo-Hub/cache"
	"github.com/bengobox/marketflow-api/internal/ent"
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
