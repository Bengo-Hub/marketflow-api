package webhooks

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	sharedcache "github.com/Bengo-Hub/cache"
	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/chatsession"
	"github.com/bengobox/marketflow-api/internal/ent/funnel"
	"github.com/bengobox/marketflow-api/internal/ent/tenant"
	"github.com/bengobox/marketflow-api/internal/httpapi"
	"github.com/bengobox/marketflow-api/internal/flp/shop"
	"github.com/bengobox/marketflow-api/internal/integrations/gcal"
	mfmiddleware "github.com/bengobox/marketflow-api/internal/middleware"
	"github.com/bengobox/marketflow-api/internal/modules/funnels"
	"github.com/bengobox/marketflow-api/internal/modules/leads"
	"github.com/bengobox/marketflow-api/internal/modules/meetings"
	tenantmod "github.com/bengobox/marketflow-api/internal/modules/tenant"
	"github.com/bengobox/marketflow-api/internal/platform/assistant"
	"github.com/bengobox/marketflow-api/internal/platform/metakeys"
	"github.com/bengobox/marketflow-api/internal/platform/salesplay"
	"github.com/bengobox/marketflow-api/internal/platform/shareddefaults"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"
)

// TenantSyncer is the interface for synchronizing tenant data from auth-api.
// Defined here to avoid import cycles.
type TenantSyncer interface {
	SyncTenant(ctx context.Context, slug string) (uuid.UUID, error)
	// Refresh brings a known tenant's status in line with auth-api.
	Refresh(ctx context.Context, slug string) error
}

// PublicHandler handles public endpoints that require no authentication.
type PublicHandler struct {
	entClient          *ent.Client
	funnelService      *funnels.Service
	leadService        *leads.Service
	meetingService     *meetings.Service
	availabilitySvc    *gcal.AvailabilityService
	// availability is the booking-settings engine (hours, closed dates, gap, reasons); nil keeps
	// the old Google-only slots.
	availability *meetings.Availability
	testimonialService TestimonialReader
	tenantSyncer       TenantSyncer
	logger             *zap.Logger
	// hasFeature reads a plan feature for the public profile (white label); nil means none.
	hasFeature func(ctx context.Context, tenantID, feature string) bool
	// cache holds public profile responses (Sprint 7 #58); nil reads the database every time.
	cache *sharedcache.Aside
	// bookingGuard caps the invites the public booking page sends (OWASP M2); nil means no caps.
	bookingGuard *meetings.BookingGuard
}

// WithBookingGuard sets the daily caps on public bookings (per visitor address, per invited
// address, per tenant).
func (h *PublicHandler) WithBookingGuard(g *meetings.BookingGuard) *PublicHandler {
	h.bookingGuard = g
	return h
}

// WithCache serves public profiles from Redis for tenantmod.PublicProfileCacheTTL. The tenant
// profile handler must share the same cache so a save drops the entry.
func (h *PublicHandler) WithCache(c *sharedcache.Aside) *PublicHandler {
	h.cache = c
	return h
}

// WithFeatureCheck sets the plan feature check the public profile uses (subscriptions
// StrictHasFeature: fail closed, and the demo bypass grants nothing).
func (h *PublicHandler) WithFeatureCheck(f func(ctx context.Context, tenantID, feature string) bool) *PublicHandler {
	h.hasFeature = f
	return h
}

// TestimonialReader is the minimal surface area PublicHandler needs from the
// testimonials module (kept as an interface so we avoid an import cycle).
type TestimonialReader interface {
	PublicListForTenant(ctx context.Context, tenantID uuid.UUID, limit int) ([]map[string]any, error)
}

// NewPublicHandler creates a new public handler.
func NewPublicHandler(entClient *ent.Client, funnelService *funnels.Service, leadService *leads.Service, meetingService *meetings.Service, availabilitySvc *gcal.AvailabilityService, testimonialReader TestimonialReader, tenantSyncer TenantSyncer, logger *zap.Logger) *PublicHandler {
	return &PublicHandler{
		entClient:          entClient,
		funnelService:      funnelService,
		leadService:        leadService,
		meetingService:     meetingService,
		availabilitySvc:    availabilitySvc,
		testimonialService: testimonialReader,
		tenantSyncer:       tenantSyncer,
		logger:             logger.Named("public"),
	}
}

// GetProfile handles GET /api/v1/public/profile/{slug}
// @Summary Get tenant profile by slug (public)
// @Description Returns public tenant profile data without authentication
// @Tags Public
// @Produce json
// @Param slug path string true "Tenant URL slug"
// @Success 200 {object} map[string]interface{}
// @Failure 404 {object} httpapi.ErrorResponse
// @Router /public/profile/{slug} [get]
func (h *PublicHandler) GetProfile(w http.ResponseWriter, r *http.Request) {
	slug := chi.URLParam(r, "slug")
	if slug == "" {
		httpapi.Error(w, http.StatusBadRequest, "invalid_slug", "slug is required", nil)
		return
	}
	// Served from Redis for a short while (Sprint 7 #58): the page is the busiest public read and
	// each build also asks subscriptions-api about white label. A profile save drops the entry; a
	// profile that is not found is never cached.
	profile, err := sharedcache.GetOrSet(r.Context(), h.cache, tenantmod.PublicProfileCacheKey(slug), tenantmod.PublicProfileCacheTTL,
		func(ctx context.Context) (map[string]any, error) { return h.publicProfile(ctx, slug) })
	if err != nil {
		httpapi.Error(w, http.StatusNotFound, "not_found", "profile not found", nil)
		return
	}
	httpapi.JSON(w, http.StatusOK, profile)
}

// errProfileNotFound means no active tenant answers to the slug or distributor ID.
var errProfileNotFound = errors.New("profile not found")

// publicProfile builds the public profile of the tenant the slug names.
func (h *PublicHandler) publicProfile(ctx context.Context, slug string) (map[string]any, error) {
	// Lookup priority: slug exact match first, then fbo_distrib_id fallback.
	// Two-step to avoid ambiguity when slug and distrib_id overlap across tenants.
	t, err := h.entClient.Tenant.Query().
		Where(tenant.SlugEQ(slug), tenant.StatusEQ("active")).
		Only(ctx)
	if err != nil {
		// Fallback: try fbo_distrib_id
		t, err = h.entClient.Tenant.Query().
			Where(tenant.FboDistribIDEQ(slug), tenant.StatusEQ("active")).
			First(ctx)
		if err != nil {
			// Profile not found in local DB. Try JIT sync if a syncer is available.
			if h.tenantSyncer != nil {
				h.logger.Info("tenant not found locally, attempting JIT sync", zap.String("slug", slug))
				_, syncErr := h.tenantSyncer.SyncTenant(ctx, slug)
				if syncErr == nil {
					// A tenant kept here as pending takes auth-api's status now (a missed approval).
					syncErr = h.tenantSyncer.Refresh(ctx, slug)
				}
				if syncErr == nil {
					// Retry lookup after sync
					t, err = h.entClient.Tenant.Query().
						Where(tenant.SlugEQ(slug), tenant.StatusEQ("active")).
						Only(ctx)
					if err != nil {
						// Try distrib_id fallback after sync
						t, err = h.entClient.Tenant.Query().
							Where(tenant.FboDistribIDEQ(slug), tenant.StatusEQ("active")).
							First(ctx)
					}
				} else {
					h.logger.Error("JIT sync failed", zap.String("slug", slug), zap.Error(syncErr))
				}
			}

			if err != nil || t == nil {
				return nil, errProfileNotFound
			}
		}
	}

	// Return only public-safe fields. The tenant UUID is left out: nothing public needs it, and some
	// services have trusted it as authority (X-Tenant-ID; OWASP review 2026-11-18).
	profile := map[string]any{
		"name":          t.Name,
		"slug":          t.Slug,
		"business_type": t.BusinessType,
		// Who the chat window speaks as: "Herine from Health & Glow".
		"assistant": assistant.For(t.BusinessType, t.Name, t.Metadata[assistant.MetaKey]),
	}
	if t.Country != nil {
		profile["country"] = *t.Country
	}
	if t.WhatsappNumber != nil {
		profile["whatsapp_number"] = *t.WhatsappNumber
	}
	// The Forever shop links need the distributor ID, store and language. flp.ForTenant fills
	// what is not stored (the slug as the distributor ID, the country's store, en), so the
	// page links every seeded product to this distributor's own shop.
	// Only allow-listed keys: metadata also holds private data such as the Marketing OS brand context.
	meta := tenantmod.PublicMetadata(shareddefaults.Meta(t))
	if b, ok := tenantmod.FLPLinks(t); ok {
		profile["fbo_distrib_id"] = b.DistribID
		profile["flp_store_code"] = b.StoreCode
		profile["flp_language"] = b.Language
		// Today's price of the distributor's own shop on each featured product, as Vera tells it.
		meta["offerings"] = shop.Priced(meta["offerings"], shop.Load(ctx, h.entClient, b.StoreCode))
	}
	profile["metadata"] = meta
	// White label (owner, 2026-11-12: the Business plan's white_label feature): the public pages
	// hide "Powered by Codevertex". Checked fail closed, so an outage keeps the badge.
	profile["white_label"] = h.hasFeature != nil && h.hasFeature(ctx, t.ID.String(), "white_label")
	// The chat assistant on the business's own website needs ai_chat_agent (Lite and up); on its
	// MarketFlow /p page it is free on every plan (owner, 2026-12-03). The widget reads this.
	profile["site_chat"] = h.hasFeature != nil && h.hasFeature(ctx, t.ID.String(), "ai_chat_agent")
	return profile, nil
}

// ListTestimonials handles GET /api/v1/public/profile/{slug}/testimonials.
// Returns up to N published testimonials for an FBO; read by the public
// /p/{slug} page.
// @Summary Public testimonials for a tenant slug
// @Tags Public
// @Produce json
// @Param slug path string true "Tenant slug"
// @Param limit query int false "Max rows (default 10, max 50)"
// @Success 200 {object} map[string]interface{}
// @Failure 404 {object} httpapi.ErrorResponse
// @Router /public/profile/{slug}/testimonials [get]
func (h *PublicHandler) ListTestimonials(w http.ResponseWriter, r *http.Request) {
	slug := chi.URLParam(r, "slug")
	if slug == "" {
		httpapi.Error(w, http.StatusBadRequest, "invalid_slug", "slug is required", nil)
		return
	}
	t, err := h.entClient.Tenant.Query().
		Where(tenant.SlugEQ(slug), tenant.StatusEQ("active")).
		Only(r.Context())
	if err != nil {
		httpapi.Error(w, http.StatusNotFound, "not_found", "profile not found", nil)
		return
	}
	limit := 10
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 && n <= 50 {
			limit = n
		}
	}
	rows, err := h.testimonialService.PublicListForTenant(r.Context(), t.ID, limit)
	if err != nil {
		// The cause is logged, never sent: a public caller must not see database details.
		h.logger.Error("public testimonials", zap.String("tenant", t.ID.String()), zap.Error(err))
		httpapi.Error(w, http.StatusInternalServerError, "query_failed", "could not load testimonials", nil)
		return
	}
	httpapi.JSON(w, http.StatusOK, map[string]any{"data": rows})
}

// GetFunnel handles GET /api/v1/public/funnels/{slug} — JSON payload for
// programmatic consumers (e.g. funnel builder preview).
// @Summary Get published funnel by slug (JSON)
// @Tags Public
// @Produce json
// @Param slug path string true "Funnel URL slug"
// @Success 200 {object} funnels.PublicFunnel
// @Failure 404 {object} httpapi.ErrorResponse
// @Router /public/funnels/{slug} [get]
func (h *PublicHandler) GetFunnel(w http.ResponseWriter, r *http.Request) {
	slug := chi.URLParam(r, "slug")
	if slug == "" {
		httpapi.Error(w, http.StatusBadRequest, "invalid_slug", "slug is required", nil)
		return
	}
	result, err := h.funnelService.GetBySlug(r.Context(), slug)
	if err != nil {
		httpapi.Error(w, http.StatusNotFound, "not_found", "funnel not found", nil)
		return
	}
	// The page posts leads to the tenant's slug, so the public view carries it. It never
	// carries the tenant id, counters or internal metadata.
	t, err := h.entClient.Tenant.Get(r.Context(), result.TenantID)
	if err != nil {
		httpapi.Error(w, http.StatusNotFound, "not_found", "funnel not found", nil)
		return
	}
	httpapi.JSON(w, http.StatusOK, funnels.ToPublic(result, t.Slug))
}

// RenderFunnel handles GET /f/{slug} — server-rendered HTML landing page.
//
// Renders `landing_page_html` if present; otherwise falls back to a built-in
// template that shows the funnel's steps + a form POSTing to
// /api/v1/public/leads/{tenant_slug}. Includes the embeddable chat widget.
// @Summary Render public funnel as HTML
// @Tags Public
// @Produce html
// @Param slug path string true "Funnel slug"
// @Success 200 {string} string "rendered HTML"
// @Router /f/{slug} [get]
func (h *PublicHandler) RenderFunnel(w http.ResponseWriter, r *http.Request) {
	slug := chi.URLParam(r, "slug")
	if slug == "" {
		http.Error(w, "slug required", http.StatusBadRequest)
		return
	}
	f, err := h.funnelService.GetBySlug(r.Context(), slug)
	if err != nil {
		http.Error(w, "funnel not found", http.StatusNotFound)
		return
	}
	// Resolve the tenant slug for the lead POST target (widget-compatible).
	t, err := h.entClient.Tenant.Get(r.Context(), f.TenantID)
	if err != nil {
		http.Error(w, "tenant missing", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=60")
	// If the tenant supplied custom HTML via the builder, serve that. We still
	// inject the lead-capture JS + widget script at the end.
	if f.LandingPageHTML != "" {
		// Sanitised again on render, so rows saved before the save-time check are safe too.
		_, _ = w.Write([]byte(funnels.SanitizeLandingHTML(f.LandingPageHTML)))
		_, _ = w.Write([]byte(funnelTail(t.Slug)))
		return
	}
	// Fallback: default template rendered from the structured fields.
	_, _ = w.Write([]byte(renderDefaultFunnel(f, t.Slug)))
}

func renderDefaultFunnel(f *ent.Funnel, tenantSlug string) string {
	brand := "#16a34a"
	if c, ok := f.Metadata["brand_color"].(string); ok {
		brand = funnels.SafeColor(c, brand)
	}
	title := f.Name
	if s, ok := f.Metadata[funnels.MetaHeadline].(string); ok && s != "" {
		title = s
	}
	subtitle := "Tell us a bit about yourself and we'll reach out within 24 hours."
	for _, k := range []string{funnels.MetaSubheadline, "subtitle"} {
		if s, ok := f.Metadata[k].(string); ok && s != "" {
			subtitle = s
			break
		}
	}
	return fmt.Sprintf(`<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8" />
<meta name="viewport" content="width=device-width,initial-scale=1" />
<title>%s</title>
<meta property="og:title" content="%s" />
<meta property="og:description" content="%s" />
<style>
  :root { --brand: %s; }
  * { box-sizing: border-box; }
  body { margin: 0; font-family: system-ui, -apple-system, Segoe UI, sans-serif; background: #f9fafb; color: #111827; }
  .wrap { max-width: 560px; margin: 0 auto; padding: 48px 20px; }
  h1 { font-size: 28px; margin: 0 0 8px; }
  p.sub { color: #6b7280; margin: 0 0 24px; }
  form { background: #fff; border: 1px solid #e5e7eb; border-radius: 12px; padding: 24px; box-shadow: 0 1px 3px rgba(0,0,0,.04); }
  label { display: block; font-size: 13px; color: #374151; margin-top: 12px; }
  input, textarea { width: 100%%; margin-top: 4px; padding: 10px 12px; border: 1px solid #d1d5db; border-radius: 8px; font-size: 14px; }
  button { margin-top: 18px; width: 100%%; padding: 12px 16px; background: var(--brand); color: #fff; border: 0; border-radius: 8px; font-size: 15px; font-weight: 600; cursor: pointer; }
  .done { text-align: center; padding: 40px 20px; color: #065f46; }
</style>
</head>
<body>
  <div class="wrap">
    <h1>%s</h1>
    <p class="sub">%s</p>
    <form id="mf-funnel" method="POST">
      <label>Name <input name="first_name" required autocomplete="given-name" /></label>
      <label>Email <input name="email" type="email" required autocomplete="email" /></label>
      <label>WhatsApp number <input name="phone" type="tel" autocomplete="tel" /></label>
      <label>What interests you? <textarea name="interest" rows="3" placeholder="Tell us what you're looking for..."></textarea></label>
      <button type="submit">Get started</button>
    </form>
    <div class="done" id="mf-done" style="display:none">
      Thanks — we'll be in touch shortly. Keep this tab open to chat with our AI assistant ↓
    </div>
  </div>
<script>
(function(){
  var tenantSlug = %q;
  var funnelSlug = %q;
  var form = document.getElementById('mf-funnel');
  var done = document.getElementById('mf-done');
  form.addEventListener('submit', function(e){
    e.preventDefault();
    var fd = new FormData(form);
    var body = {
      first_name: fd.get('first_name'),
      email: fd.get('email'),
      phone: fd.get('phone'),
      interest: fd.get('interest'),
      source: 'funnel',
      funnel_slug: funnelSlug,
      utm_source: new URLSearchParams(location.search).get('utm_source') || '',
      utm_medium: new URLSearchParams(location.search).get('utm_medium') || '',
      utm_campaign: new URLSearchParams(location.search).get('utm_campaign') || '',
      utm_content: new URLSearchParams(location.search).get('utm_content') || '',
      utm_term: new URLSearchParams(location.search).get('utm_term') || '',
      fbclid: new URLSearchParams(location.search).get('fbclid') || '',
      gclid: new URLSearchParams(location.search).get('gclid') || '',
      wbraid: new URLSearchParams(location.search).get('wbraid') || '',
      gbraid: new URLSearchParams(location.search).get('gbraid') || '',
      ttclid: new URLSearchParams(location.search).get('ttclid') || ''
    };
    fetch('/api/v1/public/leads/' + encodeURIComponent(tenantSlug), {
      method: 'POST',
      headers: {'Content-Type':'application/json'},
      body: JSON.stringify(body)
    }).then(function(r){ return r.ok; }).then(function(ok){
      if (ok) { form.style.display='none'; done.style.display='block'; }
    });
  });
})();
</script>%s
</body>
</html>`,
		htmlEscape(title), htmlEscape(title), htmlEscape(subtitle), brand,
		htmlEscape(title), htmlEscape(subtitle),
		tenantSlug, f.Slug, funnelTail(tenantSlug))
}

func funnelTail(tenantSlug string) string {
	return fmt.Sprintf(`
<script async src="/widget/chat.js" data-tenant=%q data-api-url=""></script>`, tenantSlug)
}

func htmlEscape(s string) string {
	r := strings.NewReplacer(
		"&", "&amp;",
		"<", "&lt;",
		">", "&gt;",
		`"`, "&quot;",
		"'", "&#39;",
	)
	return r.Replace(s)
}

type publicLeadInput struct {
	Email       string `json:"email"`
	Phone       string `json:"phone"`
	FirstName   string `json:"first_name"`
	LastName    string `json:"last_name"`
	Source      string `json:"source"`
	Interest    string `json:"interest"`
	LeadType    string `json:"lead_type"`
	UTMSource   string `json:"utm_source"`
	UTMMedium   string `json:"utm_medium"`
	UTMCampaign string `json:"utm_campaign"`
	// Click ids and the rest of the UTM set, kept in metadata for ad attribution (Sprint 18).
	UTMContent string `json:"utm_content"`
	UTMTerm    string `json:"utm_term"`
	FBCLID     string `json:"fbclid"`
	GCLID      string `json:"gclid"`
	WBRAID     string `json:"wbraid"` // Google's click ids for iPhone clicks without a gclid
	GBRAID     string `json:"gbraid"`
	TTCLID     string `json:"ttclid"`
	FunnelSlug string `json:"funnel_slug"`
	// FunnelVariant is the A/B version ("a" or "b") the visitor saw (Sprint 7 #53).
	FunnelVariant string         `json:"funnel_variant"`
	Answers       map[string]any `json:"answers"`
	// WhatsAppConsent is the lead's own "OK to contact me on WhatsApp" tick. Nurture sends
	// WhatsApp only when it is true (Kenya Data Protection Act; owner, 2026-11-03).
	WhatsAppConsent bool `json:"whatsapp_consent"`
	// WhatsAppPreselected says that the box was ticked when the form opened (owner, 31 December
	// 2026), with a line at the button that sending agrees to it. A box found empty then is the
	// person's own "no", which also ends a yes given earlier.
	WhatsAppPreselected bool `json:"whatsapp_preselected"`
	// Message is what the visitor typed in the chat widget before its form (their last turns), so
	// the non-lead filter reads their own words. SessionID is that chat: its stored visitor turns are
	// checked too (a client cannot leave them out), and a new lead is linked to it, so the chat
	// summary shows the contact and a permanent delete removes the chat (22 December 2026: "To
	// apply for an attachment" opened the course form and the applicant became a course lead).
	Message   string `json:"message"`
	SessionID string `json:"session_id"`
}

// Bounds for the chat behind a widget form: the message kept on the lead, and how old a chat may be.
const (
	widgetMessageMax = 2000
	widgetChatMaxAge = 24 * time.Hour
)

// widgetChat is the tenant's recent chat session the form came from, or nil.
func (h *PublicHandler) widgetChat(ctx context.Context, tenantID uuid.UUID, raw string) *ent.ChatSession {
	id, err := uuid.Parse(strings.TrimSpace(raw))
	if err != nil {
		return nil
	}
	s, err := h.entClient.ChatSession.Query().
		Where(chatsession.ID(id), chatsession.TenantID(tenantID), chatsession.StartedAtGT(time.Now().Add(-widgetChatMaxAge))).
		Only(ctx)
	if err != nil {
		return nil
	}
	return s
}

// PublicCreateLead handles POST /api/v1/public/leads/{slug}
// @Summary Public lead capture
// @Description Unauthenticated lead capture for the tenant identified by URL slug. Used by the embeddable chat widget and public funnels. Publishes `lead.created` to kick off the nurture loop.
// @Tags Public
// @Accept json
// @Produce json
// @Param slug path string true "Tenant URL slug"
// @Param request body publicLeadInput true "Lead data"
// @Success 201 {object} map[string]interface{}
// @Failure 400 {object} httpapi.ErrorResponse
// @Failure 404 {object} httpapi.ErrorResponse
// @Router /public/leads/{slug} [post]
func (h *PublicHandler) PublicCreateLead(w http.ResponseWriter, r *http.Request) {
	slug := chi.URLParam(r, "slug")
	if slug == "" {
		httpapi.Error(w, http.StatusBadRequest, "invalid_slug", "slug is required", nil)
		return
	}

	// Resolve tenant (active tenants only).
	t, err := h.entClient.Tenant.Query().
		Where(tenant.SlugEQ(slug), tenant.StatusEQ("active")).
		Only(r.Context())
	if err != nil {
		httpapi.Error(w, http.StatusNotFound, "tenant_not_found", "no tenant for slug", nil)
		return
	}
	// The lead is this tenant's, so its usage is too; the visitor's own X-Tenant-ID never counts.
	mfmiddleware.SetUsageTenant(r.Context(), t.ID.String())

	var in publicLeadInput
	if err := httpapi.DecodeJSON(r, &in); err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_body", "invalid JSON body", nil)
		return
	}
	// Every form posting here is one a person fills in (funnel /f, profile page /p, the chat
	// widget's lead, call and message forms): email AND phone are required (owner, 2026-12-01).
	if cerr := leads.CheckContact(&in.Email, &in.Phone); cerr != nil {
		httpapi.Error(w, http.StatusBadRequest, cerr.Code, cerr.Message, nil)
		return
	}

	source := in.Source
	if source == "" {
		source = "widget"
	}
	leadType := in.LeadType
	if leadType == "" {
		leadType = "customer"
	}

	input := leads.CreateInput{
		TenantID:             t.ID,
		RequireContact:       true,
		Source:               source,
		LeadType:             leadType,
		QualificationAnswers: in.Answers,
		Metadata: map[string]any{
			"captured_via": "public_endpoint",
			"captured_at":  time.Now().UTC().Format(time.RFC3339),
			// The visitor's address is not kept: nothing uses it, and the Data Protection Act 2019,
			// section 25(d), allows only the data that is needed.
			"user_agent":  r.UserAgent(),
			"referer":     r.Referer(),
			"tenant_slug": slug,
			"funnel_slug": in.FunnelSlug,
			// Recorded with when it was given, so the consent can be shown later.
			"whatsapp_consent":            in.WhatsAppConsent,
			"whatsapp_consent_at":         consentAt(in.WhatsAppConsent),
			leads.MetaWhatsAppPreselected: in.WhatsAppPreselected,
			leads.MetaWhatsAppRefusedAt:   consentAt(in.WhatsAppPreselected && !in.WhatsAppConsent),
		},
	}
	for k, v := range attributionMetadata(in) {
		input.Metadata[k] = v
	}
	// Attribute the lead to its funnel. Funnel analytics count leads by funnel_id, and before
	// this only the slug was kept in metadata, so every funnel reported zero submissions.
	if in.FunnelSlug != "" {
		if f, err := h.entClient.Funnel.Query().
			Where(funnel.TenantIDEQ(t.ID), funnel.SlugEQ(in.FunnelSlug)).
			Only(r.Context()); err == nil {
			input.FunnelID = &f.ID
			if v := funnels.NormalVariant(in.FunnelVariant); v != "" {
				input.Metadata["funnel_variant"] = v
			}
		}
	}
	if in.Email != "" {
		e := in.Email
		input.Email = &e
	}
	if in.Phone != "" {
		p := in.Phone
		input.Phone = &p
	}
	if in.FirstName != "" {
		input.FirstName = &in.FirstName
	}
	if in.LastName != "" {
		input.LastName = &in.LastName
	}
	if in.Interest != "" {
		input.Interest = &in.Interest
	}
	if in.UTMSource != "" {
		input.UTMSource = &in.UTMSource
	}
	if in.UTMMedium != "" {
		input.UTMMedium = &in.UTMMedium
	}
	if in.UTMCampaign != "" {
		input.UTMCampaign = &in.UTMCampaign
	}

	// The visitor's chat words are kept apart from a form's own message: the filter reads them with
	// ChatKind, which leaves out the job phrases a network-marketing recruit also says.
	msg := strings.TrimSpace(in.Message)
	if runes := []rune(msg); len(runes) > widgetMessageMax {
		msg = string(runes[:widgetMessageMax])
	}
	if msg != "" {
		input.Metadata["chat_message"] = msg
	}
	chat := h.widgetChat(r.Context(), t.ID, in.SessionID)

	// Someone asking for attachment, an internship or a job, or pitching their own services, is not
	// a lead (owner, 2026-11-24): nothing is stored, nurtured or counted, and the answer looks the
	// same, so a bot learns nothing. The chat behind a widget form is read too.
	filter := leads.PlatformLeadFilter().WithTenant(t.Metadata)
	kind := filter.NonLeadKind(input)
	if kind == "" {
		said := msg
		if chat != nil {
			said += "\n" + leads.VisitorText(chat.Messages)
		}
		kind = filter.ChatKind(said)
	}
	if kind != "" {
		h.logger.Info("public submission is not a lead", zap.String("tenant", t.ID.String()), zap.String("kind", kind), zap.String("source", source))
		httpapi.JSON(w, http.StatusCreated, map[string]any{"status": "received"})
		return
	}

	res, err := h.leadService.Capture(r.Context(), input)
	var limitErr *leads.LimitError
	if errors.As(err, &limitErr) {
		// plan.max_leads.mode block_all: the business takes no new leads until its period renews.
		httpapi.Error(w, http.StatusServiceUnavailable, "not_accepting", "This business is not taking new sign-ups right now. Please try again later.", nil)
		return
	}
	if err != nil {
		h.logger.Error("public lead create failed",
			zap.String("slug", slug), zap.Error(err))
		httpapi.Error(w, http.StatusInternalServerError, "create_failed", "could not create lead", nil)
		return
	}
	// A new person emits lead.created through the service's outbox (nurture auto-enrol, alerts);
	// a person the tenant already has gets the submission as an activity and lead.resubmitted,
	// so one person stays one lead (owner, 2026-11-24). A known customer with no lead gets it on
	// their contact (owner, 2026-12-02). The answer has the same fields every time: for the
	// contact case the id is the submission's activity and the status "new".
	body := map[string]any{"id": res.ActivityID, "tenant_id": t.ID, "status": "new", "created_at": time.Now().UTC()}
	if lead := res.Lead; lead != nil {
		body = map[string]any{"id": lead.ID, "tenant_id": lead.TenantID, "status": lead.Status, "created_at": lead.CreatedAt}
		// The chat that led to the form belongs to this lead now (only a chat not linked yet).
		if chat != nil && chat.LeadID == nil {
			if err := h.entClient.ChatSession.UpdateOneID(chat.ID).Where(chatsession.LeadIDIsNil()).SetLeadID(lead.ID).Exec(r.Context()); err != nil && !ent.IsNotFound(err) {
				h.logger.Warn("link widget chat to lead", zap.String("lead", lead.ID.String()), zap.Error(err))
			}
		}
	}
	if !res.Created && chat != nil {
		h.promiseKept(r.Context(), t.BusinessType, chat, in.Answers)
	}
	httpapi.JSON(w, http.StatusCreated, body)
}

// promiseKept tells the business about a form that promised an answer to someone it already knows.
// A new lead has its own alert (worker/new_lead_alert.go); a known person's form made none, so the
// promise ("the total comes to you") reached nobody. The chat is marked as one waiting for an
// answer, and worker/chat_handoff.go mails the business within a minute.
func (h *PublicHandler) promiseKept(ctx context.Context, businessType string, chat *ent.ChatSession, answers map[string]any) {
	step, _ := answers["step"].(string)
	todo := salesplay.Default(businessType).ToDo(step)
	if todo == "" {
		return
	}
	for _, k := range []string{"wants", "time"} {
		if v, _ := answers[k].(string); strings.TrimSpace(v) != "" {
			todo += " (they wrote: " + strings.Join(strings.Fields(v), " ") + ")"
		}
	}
	if r := []rune(todo); len(r) > 500 {
		todo = string(r[:500])
	}
	set, err := metakeys.Set(map[string]any{"handoff_at": time.Now().UTC().Format(time.RFC3339), "handoff_question": todo, "handoff_alerted_at": nil})
	if err == nil {
		err = h.entClient.ChatSession.Update().Where(chatsession.ID(chat.ID)).AddEscalations(1).Modify(set).Exec(ctx)
	}
	if err != nil {
		h.logger.Error("a visitor's request did not reach the business", zap.String("session", chat.ID.String()), zap.Error(err))
	}
}

// consentAt is when a consent tick was given, or nil when it was not.
func consentAt(given bool) any {
	if !given {
		return nil
	}
	return time.Now().UTC().Format(time.RFC3339)
}

// attributionMetadata keeps the non-empty click ids and extra UTM values of a public lead, each
// capped (capAttribution; Sprint 18 L52).
func attributionMetadata(in publicLeadInput) map[string]any {
	out := map[string]any{}
	for k, v := range map[string]string{
		"fbclid": in.FBCLID, "gclid": in.GCLID, "wbraid": in.WBRAID, "gbraid": in.GBRAID, "ttclid": in.TTCLID,
		"utm_content": in.UTMContent, "utm_term": in.UTMTerm,
	} {
		if v = capAttribution(k, v); v != "" {
			out[k] = v
		}
	}
	return out
}
