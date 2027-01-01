package httpapi

import (
	"context"
	ratelimit "github.com/Bengo-Hub/shared-ratelimit"
	"net/http"
	"strings"
	"time"

	"github.com/Bengo-Hub/httpware"
	authclient "github.com/Bengo-Hub/shared-auth-client"
	"github.com/go-chi/chi/v5"
	chimiddleware "github.com/go-chi/chi/v5/middleware"
	"github.com/google/uuid"
	"go.uber.org/zap"
)

// TenantSyncer defines the interface for synchronizing tenant data from auth-api.
type TenantSyncer interface {
	SyncTenant(ctx context.Context, slug string) (uuid.UUID, error)
}

// RouterDeps defines router construction dependencies.
type RouterDeps struct {
	// Limiter is the shared per-IP request limiter (nil disables it, e.g. in tests).
	Limiter *ratelimit.Limiter
	// PublicLimits are the per-IP limits on the public write routes (per minute; 0 is off).
	PublicLimits   PublicLimits
	Log            *zap.Logger
	HealthHandler  http.HandlerFunc
	MetricsHandler http.Handler
	// TenantExport streams one tenant's rows for auth-api's SSO tenant backups; it checks
	// INTERNAL_SERVICE_KEY itself (nil when no key is set).
	TenantExport http.Handler

	TenantSyncer TenantSyncer

	// Lead handlers
	LeadHandlers LeadHandlers

	// Contact handlers
	ContactHandlers ContactHandlers
	// ConsentReconfirm asks contacts whose opt-in has no recorded source to confirm it (owner
	// 2026-12-01): the Settings card and the public confirm page. Nil parts are not mounted.
	ConsentReconfirm ConsentReconfirmHandlers
	// WhatsAppPoolAsk tells notifications-api which Forever business a shared-number chat means
	// (POST /internal/whatsapp/pool-ask, service key).
	WhatsAppPoolAsk http.HandlerFunc
	// CustomerRecap is the customers' Year in Review (plan 2026-12-24): the public page a link
	// opens and the staff preview on a contact. Nil parts are not mounted.
	CustomerRecap CustomerRecapHandlers
	// Presence is the one presence across connected platforms (growth plan Phase 7). Nil parts
	// are not mounted.
	Presence PresenceHandlers

	// Knowledge base handlers
	KnowledgeHandlers KnowledgeHandlers

	// Campaign handlers
	CampaignHandlers CampaignHandlers

	// Funnel handlers
	FunnelHandlers FunnelHandlers

	// Nurture sequence handlers
	SequenceHandlers SequenceHandlers

	// Scheduled meeting handlers
	MeetingHandlers MeetingHandlers

	// Short link handlers
	ShortLinkHandlers ShortLinkHandlers

	// Webhook handlers (public, no auth)
	WebhookHandlers WebhookHandlers

	// Public handlers (no auth)
	PublicHandlers PublicHandlers

	// Admin provider handlers (platform owner only)
	AdminProviderHandlers AdminProviderHandlers

	// Admin tenants directory (platform owner only)
	AdminTenantsHandlers AdminTenantsHandlers

	// Admin service config CRUD (platform owner only)
	AdminServiceConfigHandlers AdminServiceConfigHandlers
	AdminEncryptionKeyHandlers AdminEncryptionKeyHandlers
	// Platform cost and margin report, monthly (platform owner only, Sprint 15).
	AdminCostReport http.HandlerFunc
	// AdminFollowUpBacklog enrols a tenant's never-contacted leads in its follow-up (dry run first).
	AdminFollowUpBacklog http.HandlerFunc
	// Reads the official Forever product photos again, kept at platform scope (platform owner).
	AdminFLPOfficialPhotos http.Handler
	// AdminResourcePools lists the brand resource pools and stores their files (platform owner).
	AdminResourcePools struct{ List, StoreFile http.HandlerFunc }
	// AdminBrandImagesLinkShared turns stored copies of shared files into links (dry run by default).
	AdminBrandImagesLinkShared http.HandlerFunc
	// Endpoint discovery (Sprint 25): the owner's approval page plus marketflow-ai's tool list.
	EndpointHandlers EndpointHandlers

	// Analytics handlers (tenant dashboard aggregates)
	AnalyticsHandlers AnalyticsHandlers

	// Testimonial handlers (tenant-scoped CRUD for /p/{slug})
	TestimonialHandlers TestimonialHandlers

	// SEO handlers (growth plan Phase 6, router_seo.go)
	SEOHandlers SEOHandlers

	// Integration handlers (OAuth authorize + callback for Google / Meta)
	IntegrationsHandlers IntegrationsHandlers

	// Tenant profile CRUD (FBO settings)
	TenantProfileHandlers TenantProfileHandlers

	// Tenant team member management
	TenantMemberHandlers TenantMemberHandlers

	// Auth middleware
	RequireAuthHandler func(http.Handler) http.Handler
	// CallerSync keeps the signed-in user's local MarketFlow user and role in step with SSO
	// (rbac.Service.SyncMiddleware); the role gates read them.
	CallerSync func(http.Handler) http.Handler
	// WriteGate enforces MarketFlow roles (rbac.Service.WriteGate, audit MF #5): the role ladder on
	// writes, and a restricted role's allow-list (the app reviewer) on reads and writes.
	WriteGate func(http.Handler) http.Handler
	// OutletView keeps each outlet's records apart (outletview.Middleware).
	OutletView func(http.Handler) http.Handler
	// MyAccess answers GET /api/v1/me/access: the caller's MarketFlow role for the UI.
	MyAccess             http.HandlerFunc
	RequirePlatformOwner func(http.Handler) http.Handler

	// Plan gates (middleware.PlanGate): PlanFeature passes when the tenant's plan includes any of
	// the codes, PlanRoom while the tenant is under a plan limit. Nil lets everything through.
	PlanFeature func(codes ...string) func(http.Handler) http.Handler
	PlanRoom    func(limitKey string) func(http.Handler) http.Handler
	// PlanIntegration holds a new connection (by its authorize route: google, meta, ...) to
	// max_integrations; a reconnect of a connected one passes. Nil lets everything through.
	PlanIntegration func(route string) func(http.Handler) http.Handler

	// Usage tracking middleware (fire-and-forget to subscriptions-api)
	TrackLeadCreated     func(http.Handler) http.Handler
	TrackCampaignCreated func(http.Handler) http.Handler
	TrackMeetingBooked   func(http.Handler) http.Handler

	// Internal S2S handlers — X-API-Key auth only, no JWT
	InternalLeadHandlers InternalLeadHandlers
	InternalServiceKey   string
	// ResolveTenantSlug maps an active tenant's slug to its id, so a service can name the tenant
	// by slug on internal routes that take X-Tenant-ID (nil: UUIDs only).
	ResolveTenantSlug func(ctx context.Context, slug string) (uuid.UUID, error)

	// CRM Sprint 9 handlers
	DealHandlers        DealHandlers
	PipelineHandlers    PipelineHandlers
	AccountHandlers     AccountHandlers
	ActivityHandlers    ActivityHandlers
	TaskHandlers        TaskHandlers
	CustomFieldHandlers CustomFieldHandlers
	CustomAgentHandlers CustomAgentHandlers
	MarketingOSHandlers MarketingOSHandlers
	LearningHandlers    LearningHandlers
	OnboardingHandlers  OnboardingHandlers
	BrandImageHandlers  BrandImageHandlers
	CreativeHandlers    CreativeHandlers
	PublishingHandlers  PublishingHandlers
	InboxHandlers       InboxHandlers
	AdsHandlers         AdsHandlers
	AdsSetupHandlers    AdsSetupHandlers
	SuggestionHandlers  SuggestionHandlers
	SegmentHandlers     SegmentHandlers

	// Allowed origins for CORS
	AllowedOrigins string

	// EnforceTenantHeader answers 403 when X-Tenant-ID, X-Tenant-Slug or a tenant path parameter
	// names another tenant than the token. False only logs the mismatch (rollout step).
	EnforceTenantHeader bool
}

// tenantCheck pins the tenant headers (and the tenant path parameter urlParam, when set) to the
// signed-in tenant. Handlers read X-Tenant-ID themselves, so without this any signed-in user
// could name another tenant. Platform owners, platform service keys and calls without claims
// are not checked.
func tenantCheck(deps RouterDeps, urlParam string) func(http.Handler) http.Handler {
	cfg := httpware.TenantConfig{
		ClaimsExtractor: func(ctx context.Context) (string, string, bool, bool) {
			c, ok := authclient.ClaimsFromContext(ctx)
			if !ok || c == nil {
				return "", "", false, false
			}
			// A platform App key (marketflow-ai's agent tools, the worker, the shared internal
			// service key) acts for any tenant by design: auth gives platform Apps the superuser
			// role, so they arrive as IsPlatformOwner. Every App key is IsService, a tenant's own
			// App key included (2026-12-24), so IsService alone must not skip the check.
			return c.TenantID, c.GetTenantSlug(), c.IsPlatformOwner, true
		},
		ReportOnly: !deps.EnforceTenantHeader,
		OnMismatch: func(r *http.Request, source, supplied, claimed string) {
			if deps.Log != nil {
				deps.Log.Warn("tenant in request does not match the token",
					zap.String("method", r.Method), zap.String("path", r.URL.Path),
					zap.String("source", source), zap.String("supplied", supplied), zap.String("claimed", claimed),
					zap.Bool("enforced", deps.EnforceTenantHeader))
			}
		},
	}
	if urlParam != "" {
		cfg.URLParamFunc = chi.URLParam
		cfg.URLParamName = urlParam
	}
	return httpware.TenantV2(cfg)
}

// AdminProviderHandlers groups platform provider management handlers.
type AdminProviderHandlers struct {
	Configure   http.HandlerFunc
	List        http.HandlerFunc
	GetSettings http.HandlerFunc
	Resolve     http.HandlerFunc
	SyncModels  http.HandlerFunc
	Test        http.HandlerFunc
	Deactivate  http.HandlerFunc
	// Defaults and SetDefault are the provider groups' one default each (GET and POST
	// /admin/providers/defaults).
	Defaults   http.HandlerFunc
	SetDefault http.HandlerFunc
	// Balances is each media provider's last balance (GET /admin/providers/balances).
	Balances http.HandlerFunc
	// Billing is a provider's own billing page (public GET /public/provider-billing/{provider}),
	// where the platform owner's WhatsApp balance alert forwards.
	Billing http.HandlerFunc
	// MediaRoutes and PatchMediaRoutes read and merge the model behind each media tier (GET and
	// PATCH /admin/providers/media-routes); FalPricing reads fal's prices (GET
	// /admin/providers/fal-pricing).
	MediaRoutes      http.HandlerFunc
	PatchMediaRoutes http.HandlerFunc
	FalPricing       http.HandlerFunc
	// ModelPrices, ClipTrials and StartClipTrial compare a model before a switch (model_compare.go).
	ModelPrices    http.HandlerFunc
	ClipTrials     http.HandlerFunc
	StartClipTrial http.HandlerFunc
}

// AdminTenantsHandlers groups platform tenant-directory HTTP handlers.
type AdminTenantsHandlers struct {
	List http.HandlerFunc
}

// AdminServiceConfigHandlers groups platform service-config CRUD HTTP handlers.
type AdminServiceConfigHandlers struct {
	ListPlatform   http.HandlerFunc
	UpsertPlatform http.HandlerFunc
	ListTenant     http.HandlerFunc
	UpsertTenant   http.HandlerFunc
	DeleteTenant   http.HandlerFunc
}

// EndpointHandlers are the endpoint discovery routes (Sprint 25, decision 61).
type EndpointHandlers struct {
	List          http.HandlerFunc // GET /admin/endpoints
	Decide        http.HandlerFunc // PATCH /admin/endpoints/{service}
	Scan          http.HandlerFunc // POST /admin/endpoints/scan
	InternalTools http.HandlerFunc // GET /internal/endpoints/tools?tenant_id= (service key)
}

// AdminEncryptionKeyHandlers groups the platform provider-secret encryption-key
// management HTTP handlers (view status + rotate). Platform owner only.
type AdminEncryptionKeyHandlers struct {
	Get http.HandlerFunc
	Set http.HandlerFunc
}

// LeadHandlers groups lead management HTTP handlers.
type LeadHandlers struct {
	Create http.HandlerFunc
	List   http.HandlerFunc
	Get    http.HandlerFunc
	Update http.HandlerFunc
	Delete http.HandlerFunc
	Export http.HandlerFunc
	// StopAutomation ends the lead's follow-ups and silences the assistant for it.
	StopAutomation http.HandlerFunc
	// DeletePermanent removes a lead for good (admins only); Delete marks it lost.
	DeletePermanent http.HandlerFunc
}

// InternalLeadHandlers groups service-to-service lead ingestion handlers.
// These routes are protected by X-API-Key only (no JWT required).
type InternalLeadHandlers struct {
	IngestFromService http.HandlerFunc
	// The rest of the S2S lead API: other services keep no lead copy and read and write here.
	List   http.HandlerFunc // GET /internal/leads
	Stats  http.HandlerFunc // GET /internal/leads/stats
	Get    http.HandlerFunc // GET /internal/leads/{id}
	Patch  http.HandlerFunc // PATCH /internal/leads/{id}
	Delete http.HandlerFunc // DELETE /internal/leads/{id} (marks lost)
	Import http.HandlerFunc // POST /internal/leads/import (migrations, no lead.created)
}

// PresenceHandlers serve the presence page (presence.Handler).
type PresenceHandlers struct {
	Get         http.HandlerFunc // GET /presence
	Check       http.HandlerFunc // POST /presence/check
	Push        http.HandlerFunc // POST /presence/push
	DraftBios   http.HandlerFunc // POST /presence/bios/draft
	ApproveBio  http.HandlerFunc // PUT /presence/bios/{length}
	SetAutosync http.HandlerFunc // PUT /presence/autosync

	Google        http.HandlerFunc // GET /presence/google
	GoogleCheck   http.HandlerFunc // POST /presence/google/check
	GoogleHoliday http.HandlerFunc // PUT /presence/google/holidays
	SetWeeklyPost http.HandlerFunc // PUT /presence/google/weekly-post
}

// ContactHandlers groups contact management HTTP handlers.
// ConsentReconfirmHandlers serve the consent check (consentreconfirm.Handler).
type ConsentReconfirmHandlers struct {
	Preview      http.HandlerFunc // GET /contacts/consent-reconfirm
	Start        http.HandlerFunc // POST /contacts/consent-reconfirm/start (admins)
	PublicView   http.HandlerFunc // Public: GET /public/consent/{token}
	PublicAnswer http.HandlerFunc // Public: POST /public/consent/{token}
}

// CustomerRecapHandlers serve the customers' Year in Review (customerrecap.Handler).
type CustomerRecapHandlers struct {
	PublicView     http.HandlerFunc // Public: GET /public/recap/{token}
	ContactPreview http.HandlerFunc // GET /contacts/{id}/year-in-review
	BusinessView   http.HandlerFunc // GET /analytics/year-in-review
}

type ContactHandlers struct {
	Create         http.HandlerFunc
	List           http.HandlerFunc
	Get            http.HandlerFunc
	Update         http.HandlerFunc
	Delete         http.HandlerFunc
	Get360         http.HandlerFunc // GET /contacts/{id}/360 — full 360° profile
	GetByEmail     http.HandlerFunc // GET /internal/contacts/by-email — S2S email lookup
	GetByPhone     http.HandlerFunc // GET /internal/contacts/by-phone — S2S phone lookup
	UpsertByPhone  http.HandlerFunc // POST /internal/contacts/upsert — S2S create-or-get by phone
	SearchInternal http.HandlerFunc // GET /internal/contacts/search — S2S name/email/phone search
	ReachInternal  http.HandlerFunc // GET /internal/contacts/reach: S2S keyset list with consent flags (broadcast audiences)

	// GET /internal/contacts/birthdays: S2S keyset list of contacts born on a month and day.
	BirthdaysInternal http.HandlerFunc

	BulkImport     http.HandlerFunc // POST /contacts/bulk-import — batch upsert (migrations)
	Merge          http.HandlerFunc // POST /contacts/merge — fold duplicate contacts into one survivor
	UpdateInternal http.HandlerFunc // PUT /internal/contacts/{id} — S2S edit (treasury/pos "edit customer")
	PersonsReport  http.HandlerFunc // GET /admin/persons/duplicates-report: dry run of the person merge (platform owner)
	PersonsLink    http.HandlerFunc // POST /admin/persons/link-unlinked: links keyed contacts to persons (platform owner)
	// Persons phase 2: a code-confirmed change to the shared email or phone (tenant), and the
	// identity conflict review (platform owner).
	IdentityStart     http.HandlerFunc // POST /contacts/{id}/identity/start
	IdentityConfirm   http.HandlerFunc // POST /contacts/{id}/identity/confirm
	IdentityConflicts http.HandlerFunc // GET /admin/persons/conflicts
	IdentityResolve   http.HandlerFunc // POST /admin/persons/conflicts/{contactID}/resolve
	DeleteInternal    http.HandlerFunc // DELETE /internal/contacts/{id} — S2S delete (treasury "delete customer")
	GetInternal       http.HandlerFunc // GET /internal/contacts/{id}?tenant_id= — S2S read by id
	BatchInternal     http.HandlerFunc // POST /internal/contacts/batch — S2S read of up to 200 ids
}

// KnowledgeHandlers groups knowledge base HTTP handlers.
type KnowledgeHandlers struct {
	CreateEntry http.HandlerFunc
	ListEntries http.HandlerFunc
	GetEntry    http.HandlerFunc
	UpdateEntry http.HandlerFunc
	DeleteEntry http.HandlerFunc
	ImportCSV   http.HandlerFunc
	// FAQ suggestions from answers rated helpful (Sprint 25).
	ApproveSuggestion  http.HandlerFunc
	RejectSuggestion   http.HandlerFunc
	InternalSuggestFAQ http.HandlerFunc
}

// CampaignHandlers groups campaign management HTTP handlers.
type CampaignHandlers struct {
	Create  http.HandlerFunc
	List    http.HandlerFunc
	Get     http.HandlerFunc
	Update  http.HandlerFunc
	Delete  http.HandlerFunc
	Pause   http.HandlerFunc
	Resume  http.HandlerFunc
	SendSMS http.HandlerFunc
	// SendRecap sends the customers their Year in Review links (POST .../send-recap).
	SendRecap http.HandlerFunc
	// RecapOptions is what the send dialog may offer (GET /campaigns/year-in-review).
	RecapOptions http.HandlerFunc
	// DeletePermanent removes the campaign record for good (admins only); Delete marks it completed.
	DeletePermanent http.HandlerFunc
}

// FunnelHandlers groups funnel management HTTP handlers.
type FunnelHandlers struct {
	Create    http.HandlerFunc
	List      http.HandlerFunc
	Get       http.HandlerFunc
	Update    http.HandlerFunc
	Delete    http.HandlerFunc
	Publish   http.HandlerFunc
	Analytics http.HandlerFunc
	// Purge deletes an archived funnel for good (admins).
	Purge http.HandlerFunc
}

// SequenceHandlers groups nurture sequence HTTP handlers.
type SequenceHandlers struct {
	Create    http.HandlerFunc
	List      http.HandlerFunc
	Get       http.HandlerFunc
	Update    http.HandlerFunc
	Delete    http.HandlerFunc
	Analytics http.HandlerFunc
}

// MeetingHandlers groups scheduled meeting HTTP handlers.
type MeetingHandlers struct {
	Create http.HandlerFunc
	List   http.HandlerFunc
	Get    http.HandlerFunc
	Update http.HandlerFunc
	Delete http.HandlerFunc
	// Reschedule moves a scheduled meeting with a reason; its calendar invite follows.
	Reschedule http.HandlerFunc
	// Time blocks: busy times booking never offers (list, add, remove).
	ListBlocks  http.HandlerFunc
	CreateBlock http.HandlerFunc
	DeleteBlock http.HandlerFunc
	// Availability: the business's reasons and free slots on a date (the AI's check_availability).
	Availability http.HandlerFunc
	// Booking settings (Settings > Booking): GET for members, PUT for admins (rbac settings).
	GetBookingSettings http.HandlerFunc
	PutBookingSettings http.HandlerFunc
}

// AnalyticsHandlers groups dashboard/aggregate HTTP handlers.
type AnalyticsHandlers struct {
	Dashboard       http.HandlerFunc
	TenantAudit     http.HandlerFunc
	PlatformUsage   http.HandlerFunc
	PlatformAudit   http.HandlerFunc
	CampaignMetrics http.HandlerFunc
	SequenceMetrics http.HandlerFunc
	ProfileMetrics  http.HandlerFunc
	ROI             http.HandlerFunc // GET /analytics/roi: return on each campaign
	Report          http.HandlerFunc // GET /analytics/report: the report as pdf, csv or xlsx
}

// IntegrationsHandlers groups OAuth authorize + callback endpoints
// (Google Calendar, Meta) and any related per-tenant integration management.
type IntegrationsHandlers struct {
	// SetPageWebsite is POST /integrations/facebook-pages/{id}/website (owner, 2026-11-30).
	SetPageWebsite                    http.HandlerFunc
	AvailableIntegrations             http.HandlerFunc
	GoogleAuthorize                   http.HandlerFunc
	GoogleCallback                    http.HandlerFunc
	UpdateGoogleCalendarBusinessHours http.HandlerFunc
	MetaAuthorize                     http.HandlerFunc
	MetaCallback                      http.HandlerFunc
	MetaDataDeletion                  http.HandlerFunc // Public, signed_request
	MetaDeauthorize                   http.HandlerFunc // Public, signed_request
	MetaDeletionStatus                http.HandlerFunc // Public
	TikTokAuthorize                   http.HandlerFunc
	TikTokCallback                    http.HandlerFunc
	TikTokCreatorAuthorize            http.HandlerFunc
	TikTokCreatorCallback             http.HandlerFunc
	TikTokBusinessAuthorize           http.HandlerFunc
	TikTokBusinessCallback            http.HandlerFunc
	TikTokConnectAll                  http.HandlerFunc
	YouTubeAuthorize                  http.HandlerFunc
	YouTubeCallback                   http.HandlerFunc
	GoogleAdsAuthorize                http.HandlerFunc
	GoogleAdsCallback                 http.HandlerFunc
	SearchConsoleAuthorize            http.HandlerFunc
	SearchConsoleCallback             http.HandlerFunc
	// Google Business Profile (owner 2026-12-20: MarketFlow owns the connection, not ordering).
	GoogleBusinessAuthorize      http.HandlerFunc
	GoogleBusinessCallback       http.HandlerFunc // Public, signed state
	GoogleBusinessLocations      http.HandlerFunc
	GoogleBusinessChooseLocation http.HandlerFunc
	GoogleBusinessPush           http.HandlerFunc // Public, Google OIDC (Pub/Sub push)
	ListTenant                   http.HandlerFunc
	DisconnectTenant             http.HandlerFunc
}

// WebhookHandlers groups webhook HTTP handlers (public, no auth).
type WebhookHandlers struct {
	MetaVerify            http.HandlerFunc
	MetaLeadgen           http.HandlerFunc
	NotificationsDelivery http.HandlerFunc
	TikTokLeads           http.HandlerFunc
}

// PublicHandlers groups public HTTP handlers (no auth).
type PublicHandlers struct {
	GetProfile         http.HandlerFunc
	GetFunnel          http.HandlerFunc
	RenderFunnel       http.HandlerFunc
	CreateLead         http.HandlerFunc
	RecordProfileEvent http.HandlerFunc
	ListTestimonials   http.HandlerFunc
	FunnelStepView     http.HandlerFunc
	GetAvailability    http.HandlerFunc
	CreateBooking      http.HandlerFunc
	// BookingOptions (reasons, length, time zone) and BookingDays (dates with a free slot).
	BookingOptions http.HandlerFunc
	BookingDays    http.HandlerFunc
	// SitemapProfiles lists the public profile pages for marketflow-ui's sitemap.xml.
	SitemapProfiles http.HandlerFunc
	// SitemapFunnels lists the published funnel pages (/f/{slug}) for the same sitemap.
	SitemapFunnels http.HandlerFunc
}

// TenantProfileHandlers groups tenant profile settings endpoints.
type TenantProfileHandlers struct {
	Get    http.HandlerFunc
	Update http.HandlerFunc
	// BusinessTypes lists the business types an owner can pick (Sprint 7 #32).
	BusinessTypes http.HandlerFunc
	// LeadFilter shows the platform's lead filter words and the tenant's own (item 61).
	LeadFilter http.HandlerFunc
	// LeadResponse shows the tenant's lead response settings beside the platform defaults (item 62).
	LeadResponse http.HandlerFunc
	// LeadScoring shows, saves and resets the tenant's lead scoring rules (inherited from the platform).
	LeadScoring, PutLeadScoring, ResetLeadScoring http.HandlerFunc
	// RunAds shows the tenant's Run ads defaults beside the platform's (item 64).
	RunAds http.HandlerFunc
	// KESRate is KES per unit of the tenant's currency, for forms feeding a KES engine (item 57).
	KESRate http.HandlerFunc
	// Sources lists the settings other services own; SyncSource reads one again now (item 75).
	Sources    http.HandlerFunc
	SyncSource http.HandlerFunc
	// WhatsAppNumbersInternal is GET /internal/tenants/whatsapp-numbers (S2S): the business
	// WhatsApp numbers notifications-api falls back to for platform broadcasts.
	WhatsAppNumbersInternal http.HandlerFunc
}

// TenantMemberHandlers groups team member management endpoints.
type TenantMemberHandlers struct {
	List       http.HandlerFunc
	Invite     http.HandlerFunc
	UpdateRole http.HandlerFunc
	Remove     http.HandlerFunc
}

// TestimonialHandlers groups authenticated testimonial CRUD endpoints.
type TestimonialHandlers struct {
	List   http.HandlerFunc
	Create http.HandlerFunc
	Update http.HandlerFunc
	Delete http.HandlerFunc
	// Review of customers' and website testimonials (tenant admin or platform admin).
	Approve http.HandlerFunc
	Reject  http.HandlerFunc
	// Video sets an uploaded video as the testimonial's: POST /testimonials/{id}/video.
	Video http.HandlerFunc
	// Submit is the public link: POST /public/testimonials/{slug}.
	Submit http.HandlerFunc
}

// ShortLinkHandlers groups short link HTTP handlers.
type ShortLinkHandlers struct {
	Create   http.HandlerFunc
	List     http.HandlerFunc
	Redirect http.HandlerFunc // Public — no auth, GET /s/{code}
}

// DealHandlers groups deal management HTTP handlers.
type DealHandlers struct {
	Create   http.HandlerFunc
	List     http.HandlerFunc
	Get      http.HandlerFunc
	Update   http.HandlerFunc
	Move     http.HandlerFunc
	MarkWon  http.HandlerFunc
	MarkLost http.HandlerFunc
	Delete   http.HandlerFunc
	// PriceOptions lists what a deal line can link to; Totals sums a pipeline's stages.
	PriceOptions http.HandlerFunc
	Totals       http.HandlerFunc
}

// PipelineHandlers groups pipeline and stage HTTP handlers.
type PipelineHandlers struct {
	Create      http.HandlerFunc
	List        http.HandlerFunc
	Get         http.HandlerFunc
	Update      http.HandlerFunc
	Delete      http.HandlerFunc
	CreateStage http.HandlerFunc
	UpdateStage http.HandlerFunc
	DeleteStage http.HandlerFunc
}

// AccountHandlers groups account (company) HTTP handlers.
type AccountHandlers struct {
	Create       http.HandlerFunc
	List         http.HandlerFunc
	Get          http.HandlerFunc
	Update       http.HandlerFunc
	Delete       http.HandlerFunc
	ListContacts http.HandlerFunc
}

// ActivityHandlers groups activity timeline HTTP handlers.
type ActivityHandlers struct {
	Log             http.HandlerFunc
	GetTimeline     http.HandlerFunc
	LeadTimeline    http.HandlerFunc
	ContactTimeline http.HandlerFunc
	DealTimeline    http.HandlerFunc
}

// SuggestionHandlers groups proactive suggestion HTTP handlers.
type SuggestionHandlers struct {
	List    http.HandlerFunc
	Dismiss http.HandlerFunc
}

// TaskHandlers groups task HTTP handlers.
type TaskHandlers struct {
	Create   http.HandlerFunc
	List     http.HandlerFunc
	Get      http.HandlerFunc
	Update   http.HandlerFunc
	Complete http.HandlerFunc
	Delete   http.HandlerFunc
}

// CustomFieldHandlers groups custom field definition and value HTTP handlers.
type CustomFieldHandlers struct {
	CreateDef        http.HandlerFunc
	ListDefs         http.HandlerFunc
	UpdateDef        http.HandlerFunc
	DeleteDef        http.HandlerFunc
	SetLeadValues    http.HandlerFunc
	GetLeadValues    http.HandlerFunc
	SetContactValues http.HandlerFunc
	GetContactValues http.HandlerFunc
	SetDealValues    http.HandlerFunc
	GetDealValues    http.HandlerFunc
}

// MarketingOSHandlers groups the Marketing OS endpoints owned by marketflow-api
// (brand context, team member overrides, and the context marketflow-ai reads).
type MarketingOSHandlers struct {
	GetBrandContext http.HandlerFunc
	PutBrandContext http.HandlerFunc
	ListTeam        http.HandlerFunc
	PutTeamMember   http.HandlerFunc
	GetSettings     http.HandlerFunc
	PutSettings     http.HandlerFunc
	InternalContext http.HandlerFunc
	// BusinessFacts is what the chat may state as true about the business (service key only).
	BusinessFacts http.HandlerFunc
	// Results are the business's marketing figures for the team's analyst (service key only).
	Results http.HandlerFunc
	// SetupTeam fits the prebuilt team to the business (portal); InternalSetupTeam is the same
	// for marketflow-ai (service key).
	SetupTeam         http.HandlerFunc
	InternalSetupTeam http.HandlerFunc
	// ListTeamRuns is what the team worked on (owner and admins); InternalKeepTeamRun takes each
	// finished turn from marketflow-ai (service key only).
	ListTeamRuns        http.HandlerFunc
	InternalKeepTeamRun http.HandlerFunc
	// FindComplaints is the Fix step's search, for the owner to review.
	FindComplaints http.HandlerFunc
	// GetResearch reads what the weekly competitor scan found.
	GetResearch http.HandlerFunc
	// PutCompetitorDomain sets the website the scan searches for a competitor name.
	PutCompetitorDomain http.HandlerFunc
	// PutPlay turns one research play on or off.
	PutPlay http.HandlerFunc
	// Brand context suggestions from the weekly research: list, approve, dismiss.
	ListBrandSuggestions http.HandlerFunc
	// TodayPrompts is "Made for you today": the day's suggested video and poster requests.
	TodayPrompts           http.HandlerFunc
	ApproveBrandSuggestion http.HandlerFunc
	DismissBrandSuggestion http.HandlerFunc
}

// LearningHandlers are the internal routes of what the Marketing OS learns (Sprint 25).
type LearningHandlers struct {
	Phrases http.HandlerFunc
	Record  http.HandlerFunc
}

// BrandImageHandlers are the tenant's brand images (private, short-lived links).
type BrandImageHandlers struct {
	List   http.HandlerFunc
	Upload http.HandlerFunc
	Delete http.HandlerFunc
	// Update marks a picture as a screenshot of the business's app, or back (optional).
	Update http.HandlerFunc
	// ImportSite links pictures from the tenant's own website (optional).
	ImportSite http.HandlerFunc
	// Brand face consents (optional); the write gate lets only an admin change them.
	ListFaces, SwitchFaces, AddFace, RemoveFace http.HandlerFunc
}

// OnboardingHandlers groups the setup checklist and the brand context draft.
type OnboardingHandlers struct {
	Checklist http.HandlerFunc
	Dismiss   http.HandlerFunc
	Draft     http.HandlerFunc
	// MarkStep marks a quick start step done (plan, widget, share_page).
	MarkStep http.HandlerFunc
	// SeedTenant and SeedAll fill a tenant's empty defaults from its own sources (platform owner,
	// under /admin/tenants).
	SeedTenant http.HandlerFunc
	SeedAll    http.HandlerFunc
}

// CreativeHandlers groups the Creative Studio endpoints (briefs, poster
// versions, review links).
type CreativeHandlers struct {
	Downloaded        http.HandlerFunc // POST /creative/assets/{id}/downloaded
	DownloadFile      http.HandlerFunc // GET /creative/assets/{id}/file (Content-Disposition: attachment)
	ListBriefs        http.HandlerFunc
	SearchOfferings   http.HandlerFunc
	AdTemplates       http.HandlerFunc // GET /creative/ad-templates (the Studio's template picker)
	VideoDefaults     http.HandlerFunc // GET /creative/video-defaults (the size a video ad gets when left alone)
	CreateBrief       http.HandlerFunc
	StartUpload       http.HandlerFunc // POST /creative/uploads (an owner's own video)
	ListUploads       http.HandlerFunc // GET /creative/uploads?use= (finished uploads)
	InputSpace        http.HandlerFunc // GET /creative/inputs (device uploads: space, recycle rule, Keep marks)
	KeepInput         http.HandlerFunc // PUT /creative/inputs/{kind}/{id}/keep
	PreviewSettings   http.HandlerFunc // GET and PUT /creative/preview-settings (private previews)
	CompleteUpload    http.HandlerFunc // POST /creative/uploads/{id}/complete
	GetBrief          http.HandlerFunc
	UpdateBrief       http.HandlerFunc
	LeadPage          http.HandlerFunc
	AssetCandidates   http.HandlerFunc // GET /creative/briefs/{id}/assets (the picture picker)
	FindMoreAssets    http.HandlerFunc // POST /creative/briefs/{id}/assets/find
	GenerateAssets    http.HandlerFunc // POST /creative/briefs/{id}/assets/generate (pictures made with AI)
	CreateVersion     http.HandlerFunc
	GetVersion        http.HandlerFunc
	Approve           http.HandlerFunc
	Discard           http.HandlerFunc
	DeleteBrief       http.HandlerFunc
	DeleteVersion     http.HandlerFunc // DELETE /creative/versions/{id}: a never-approved version, permanently
	RestoreVersion    http.HandlerFunc // POST /creative/versions/{id}/restore: a discarded version back
	Revise            http.HandlerFunc
	Correct           http.HandlerFunc // POST /creative/versions/{id}/correct: honest wording for what the compliance gate holds back
	Extend            http.HandlerFunc
	CreateMotion      http.HandlerFunc
	MotionIdea        http.HandlerFunc // POST /creative/versions/{id}/motion-idea: the movement Make it move starts with
	CreateVideoAd     http.HandlerFunc
	UpdateScript      http.HandlerFunc
	RenderVideoAd     http.HandlerFunc
	VideoBudget       http.HandlerFunc // POST /creative/versions/{id}/budget: one video's own budget
	RetryVideoAd      http.HandlerFunc // POST /creative/versions/{id}/retry (a failed video ad, any step)
	Redraw            http.HandlerFunc // POST /creative/versions/{id}/redraw: a poster made again with the latest rules, the old one deleted
	MakeStoryboard    http.HandlerFunc
	ApproveStoryboard http.HandlerFunc
	ReviseVideoAd     http.HandlerFunc
	ChangeScene       http.HandlerFunc // POST /creative/versions/{id}/scenes/{scene}/change (scene_change.go)
	HookVariant       http.HandlerFunc // POST /creative/versions/{id}/hook-variant (hook_variant.go)
	StoryCover        http.HandlerFunc // POST /creative/briefs/{id}/story-cover (story_cover.go)
	QuoteVideoAd      http.HandlerFunc
	CaptionContacts   http.HandlerFunc
	PostPreset        http.HandlerFunc // POST /creative/versions/{id}/post-preset: caption, links, privacy link
	TeaserSeries      http.HandlerFunc // POST /creative/teaser-series: 3 to 5 linked briefs
	StorySeries       http.HandlerFunc // POST /creative/story-series: 3 to 8 drama episodes with recurring characters
	SeriesBoard       http.HandlerFunc // GET /creative/briefs/{id}/series: the ad's series in order, with statuses
	TextCard          http.HandlerFunc // POST /creative/briefs/{id}/text-card: a free card for a post with no picture
	RecomposeEndCard  http.HandlerFunc
	ResetSettings     http.HandlerFunc
	JobCallback       http.HandlerFunc // S2S: POST /internal/creative/jobs/{id} from marketflow-ai
	// OSTurnEvent is S2S POST /internal/creative/os-turn/events: marketflow-ai's background
	// make-media for a WhatsApp turn failed, and the requester is told.
	OSTurnEvent       http.HandlerFunc
	CreateReviewLink  http.HandlerFunc
	RevokeReviewLinks http.HandlerFunc
	OpenReview        http.HandlerFunc // Public — GET /r/{token}
	// PPB advert approval references of a pharmacy's medicine ads (owner, 2026-11-14).
	ListPPBApprovals http.HandlerFunc // GET /creative/ppb-approvals
	SetPPBApproval   http.HandlerFunc // PUT /creative/ppb-approvals (owner or admin)
	BriefPPBApproval http.HandlerFunc // GET /creative/briefs/{id}/ppb-approval
	// Video sharing between businesses (owner, 2026-12-01; modules/videoshare): reads for every
	// member, changes for the business's admins (write gate).
	ListShares   http.HandlerFunc // GET /creative/shares
	ShareVideos  http.HandlerFunc // GET /creative/shares/videos
	GetShare     http.HandlerFunc // GET /creative/shares/{id}
	RequestShare http.HandlerFunc // POST /creative/shares/requests
	OfferShare   http.HandlerFunc // POST /creative/shares/offers
	ShareCode    http.HandlerFunc // POST /creative/shares/codes
	ApproveShare http.HandlerFunc // POST /creative/shares/{id}/approve
	DeclineShare http.HandlerFunc // POST /creative/shares/{id}/decline
	RevokeShare  http.HandlerFunc // POST /creative/shares/{id}/revoke
}

// AdsSetupHandlers groups the ads account setup assistant's routes (plan item 65).
type AdsSetupHandlers struct {
	List http.HandlerFunc
	Get  http.HandlerFunc
	Fix  http.HandlerFunc
	// Confirm ticks a point no platform lets MarketFlow read (adsetup/confirm.go).
	Confirm http.HandlerFunc
	// The auto-optimiser (owner, 2026-11-30): its log, Undo, Approve, Dismiss and "check now";
	// InternalLeadReady is the service-key run of an approved change; GoogleLeadForm is Google's
	// lead form webhook (public, its own key).
	OptimiseLog, OptimiseUndo, OptimiseApprove, OptimiseDismiss, OptimiseNow http.HandlerFunc
	// OptimiseRetry is Try again on one refused change; OptimiseDelete removes a closed one for good.
	OptimiseRetry, OptimiseDelete http.HandlerFunc
	// VideoTest adds a test ad group without our videos to a Google campaign (auto_videotest.go).
	VideoTest http.HandlerFunc
	// SetCampaignVideos sets how many of our videos a Google campaign links (videos.go).
	SetCampaignVideos                 http.HandlerFunc
	InternalLeadReady, GoogleLeadForm http.HandlerFunc
	// GoogleAssets reads a campaign's assets, ours and Google-made (plan M2); GetPreferences and
	// PutPreferences are the business's ad automation choices.
	GoogleAssets, GetPreferences, PutPreferences http.HandlerFunc
	// GoogleCampaignSetup is one Google campaign's setup list (campaign_setup.go).
	GoogleCampaignSetup http.HandlerFunc
	// CampaignLeadPage makes a running Google campaign's lead page and links it (auto_funnel.go).
	CampaignLeadPage http.HandlerFunc
	// LibraryUsage is the business's kept files and uploads against its plan (plan M3).
	LibraryUsage http.HandlerFunc
}

// AdsHandlers groups the paid ads routes (Sprint 18).
type AdsHandlers struct {
	// AdAccounts and SetAdAccount: which ad account each platform's ads run on (item 70).
	AdAccounts   http.HandlerFunc
	SetAdAccount http.HandlerFunc
	// BoostPreset is GET /ads/boost-preset: what the Boost dialog starts with (item 72).
	BoostPreset http.HandlerFunc
	// BoostAudience is GET /ads/boost-audience: the interests a Meta ad's audience starts from.
	BoostAudience http.HandlerFunc
	Accounts      http.HandlerFunc
	CreateKES     http.HandlerFunc
	Quote         http.HandlerFunc
	// BudgetCheck is POST /ads/budget-check: the shared check of daily budgets, days and total
	// cap against each selected platform's lowest daily budget (adbudget).
	BudgetCheck http.HandlerFunc
	// BoostReview is POST /ads/boost-review: tips (area, budget, adults) with their fix.
	BoostReview http.HandlerFunc
	// GeoCities is GET /ads/geo/cities: places a boost can target.
	GeoCities   http.HandlerFunc
	Boost       http.HandlerFunc
	Get         http.HandlerFunc
	ConfirmPaid http.HandlerFunc
	Retry       http.HandlerFunc
	// ChangeGoal is POST /ads/boosts/{id}/goal: the same ad for another goal (change_goal.go).
	ChangeGoal http.HandlerFunc
	// ChangeText is POST /ads/boosts/{id}/text: new words for an ad that has not started (change_text.go).
	ChangeText http.HandlerFunc
	Pause      http.HandlerFunc
	Resume     http.HandlerFunc
	// ResumeAd switches back on one ad the budget optimiser paused.
	ResumeAd http.HandlerFunc
	// BoostOTP sends the WhatsApp confirmation code a large boost needs.
	BoostOTP http.HandlerFunc
	// Google Ads (googleads module): connected accounts, campaign results, conversion mapping.
	GoogleAccounts          http.HandlerFunc
	GoogleCampaigns         http.HandlerFunc
	GoogleConversionActions http.HandlerFunc
	GoogleSetMapping        http.HandlerFunc
	// Campaigns is the unified list over every connected ad account; CampaignDetail one campaign
	// with its days; CampaignPause and CampaignResume change it on its platform (admins).
	Campaigns      http.HandlerFunc
	CampaignDetail http.HandlerFunc
	CampaignPause  http.HandlerFunc
	CampaignResume http.HandlerFunc
	// CampaignEnd ends a campaign for good on its platform (admins, audit logged).
	CampaignEnd http.HandlerFunc
	// CampaignBudget reads a running campaign's budget, total limit and end date;
	// CampaignBudgetChange changes them (admins; raises wait for approval, plan section O).
	CampaignBudget       http.HandlerFunc
	CampaignBudgetChange http.HandlerFunc
	// OSTurnBoostQuote, OSTurnBoost and OSTurnBoostOTP are S2S POST
	// /internal/ads/os-turn/boost-quote, /boost and /boost-otp: boost from WhatsApp (marketflow-ai).
	OSTurnBoostQuote http.HandlerFunc
	OSTurnBoost      http.HandlerFunc
	OSTurnBoostOTP   http.HandlerFunc
	// Run ads (item 64): POST /ads/plan, /ads/run, /ads/run/otp and /ads/run/{id}/done, and the
	// WhatsApp S2S routes /internal/ads/os-turn/run-ads-plan, /run-ads and /run-ads-otp.
	Plan          http.HandlerFunc
	Run           http.HandlerFunc
	RunOTP        http.HandlerFunc
	RunDone       http.HandlerFunc
	OSTurnRunPlan http.HandlerFunc
	OSTurnRun     http.HandlerFunc
	OSTurnRunOTP  http.HandlerFunc
}

// InboxHandlers groups the social inbox routes (Sprint 22).
type InboxHandlers struct {
	List    http.HandlerFunc
	Reply   http.HandlerFunc
	Handled http.HandlerFunc
	Promote http.HandlerFunc
	// Hide hides or unhides a comment; Delete deletes it (Facebook Page and Instagram only).
	Hide   http.HandlerFunc
	Delete http.HandlerFunc
	// PrivateReply answers a comment with the one private message the platform allows.
	PrivateReply http.HandlerFunc
}

// PublishingHandlers groups the organic publishing routes (Sprint 16).
type PublishingHandlers struct {
	Accounts http.HandlerFunc
	Schedule http.HandlerFunc
	// Prepare starts a video's 9:16 copy when the publish dialog opens.
	Prepare http.HandlerFunc
	List    http.HandlerFunc
	Cancel  http.HandlerFunc
	Retry   http.HandlerFunc
	Move    http.HandlerFunc
	// Update edits a post that has not started (caption); Delete removes a post record for good.
	Update http.HandlerFunc
	Delete http.HandlerFunc
	// DeleteFromPlatform deletes a published post from its platform, where the API allows it.
	DeleteFromPlatform http.HandlerFunc
	// SetAudience changes a posted YouTube video's made-for-kids setting.
	SetAudience http.HandlerFunc
	// OSTurnPublish is S2S POST /internal/creative/os-turn/publish: approve and post a finished
	// ad from WhatsApp (Sprint 17), organic only.
	OSTurnPublish http.HandlerFunc
	// OSTurnPostPlan is S2S POST /internal/creative/os-turn/post-plan and PostPlan is GET
	// /publishing/post-plan: what a finished video is posted with, one rule for both.
	OSTurnPostPlan http.HandlerFunc
	PostPlan       http.HandlerFunc
	// TikTokCreatorInfo reads creator_info for the publish dialog's TikTok options.
	TikTokCreatorInfo http.HandlerFunc
	// YouTubePlaylists lists a channel's playlists for the publish dialog.
	YouTubePlaylists http.HandlerFunc
	// TikTokWebhook is the TikTok developer app webhook (public, signature verified).
	TikTokWebhook http.HandlerFunc
	// BestTimes and SaveBestTimes are the tenant's posting windows and cadence (GET and PUT
	// /publishing/best-times).
	BestTimes     http.HandlerFunc
	SaveBestTimes http.HandlerFunc
	// UploadQuote is GET /publishing/upload-quote: what posting an owner's own upload costs.
	UploadQuote http.HandlerFunc
}

// CustomAgentHandlers groups custom agent HTTP handlers.
type CustomAgentHandlers struct {
	Create     http.HandlerFunc
	List       http.HandlerFunc
	Get        http.HandlerFunc
	Update     http.HandlerFunc
	Delete     http.HandlerFunc
	ListRuns   http.HandlerFunc
	TriggerRun http.HandlerFunc
	// Templates and HireTemplate serve the agent store (Sprint 20).
	Templates    http.HandlerFunc
	HireTemplate http.HandlerFunc
	// PutAutopilot and RollbackAutopilot save an ad autopilot's settings (Sprint 20).
	PutAutopilot      http.HandlerFunc
	RollbackAutopilot http.HandlerFunc
	// DryRunAutopilot previews the next run and the month's credits, spending nothing.
	DryRunAutopilot http.HandlerFunc
	// AutopilotDashboard reads an ad autopilot's drafts waiting for the owner and its last 7 days.
	AutopilotDashboard http.HandlerFunc
	// Agent proposals (Sprint 20 #83, #84): the list, Approve and Dismiss, the content planner's
	// settings, and the internal routes marketflow-ai's tools call.
	ListProposals            http.HandlerFunc
	ApproveProposal          http.HandlerFunc
	DismissProposal          http.HandlerFunc
	PutPlanner               http.HandlerFunc
	InternalCreateProposal   http.HandlerFunc
	InternalCampaignInsights http.HandlerFunc
	// The veto-window mode (Sprint 20, owner 2026-11-14): whether the tenant may use it and its
	// terms, the agents' posts in their window, the signed-in veto, and the public cancel link.
	GetAutoPublish http.HandlerFunc
	PutAutoPublish http.HandlerFunc
	AutopilotPosts http.HandlerFunc
	AutopilotVeto  http.HandlerFunc
	// AutopilotVetoJob cancels one account's post of a video (owner 2026-11-14); the others stay.
	AutopilotVetoJob http.HandlerFunc
	PublicVetoView   http.HandlerFunc // Public: GET /public/autopilot/veto/{token}
	PublicVetoPost   http.HandlerFunc // Public: POST /public/autopilot/veto/{token}
	// GetAutopilotPlan is the plan's Autopilot allowance (owner 2026-11-14): included, limit, active.
	GetAutopilotPlan http.HandlerFunc
}

// SegmentHandlers groups segment management HTTP handlers.
type SegmentHandlers struct {
	Create   http.HandlerFunc
	List     http.HandlerFunc
	Get      http.HandlerFunc
	Update   http.HandlerFunc
	Delete   http.HandlerFunc
	Evaluate http.HandlerFunc
	// ListInternal is GET /internal/segments?tenant_id= (service key), the broadcast audience picker.
	ListInternal http.HandlerFunc
}

// PublicLimits are per-IP request limits per minute on the public routes, each with its own
// counter (Sprint 7 #61).
type PublicLimits struct {
	Leads    int
	Bookings int
	Events   int
	Reads    int // public pages and their JSON, short links, review links, OAuth callbacks
	Webhooks int // Meta and TikTok webhooks, Meta's data deletion and deauthorize callbacks
}

// perIP returns a named per-IP limit of n a minute, with its own counter apart from the global
// one, or a pass-through when there is no limiter or n is 0.
func perIP(l *ratelimit.Limiter, name string, n int) func(http.Handler) http.Handler {
	if l == nil || n <= 0 {
		return func(next http.Handler) http.Handler { return next }
	}
	return l.MiddlewareWith(ratelimit.IPKey, ratelimit.Options{Name: name, Limit: n, Window: time.Minute})
}

// passThrough is a middleware that does nothing.
func passThrough(next http.Handler) http.Handler { return next }

// NewRouter wires HTTP routes.
func NewRouter(deps RouterDeps) http.Handler {
	// planFeature and planRoom are the plan gates, or pass-throughs when they are not wired.
	planFeature := func(codes ...string) func(http.Handler) http.Handler {
		if deps.PlanFeature == nil {
			return passThrough
		}
		return deps.PlanFeature(codes...)
	}
	planRoom := func(limitKey string) func(http.Handler) http.Handler {
		if deps.PlanRoom == nil {
			return passThrough
		}
		return deps.PlanRoom(limitKey)
	}
	planIntegration := func(route string) func(http.Handler) http.Handler {
		if deps.PlanIntegration == nil {
			return passThrough
		}
		return deps.PlanIntegration(route)
	}
	r := chi.NewRouter()
	r.Use(httpware.RequestID)
	// Never chi RealIP: it trusts client-sent True-Client-IP/X-Forwarded-For.
	r.Use(ratelimit.TrustedRealIP)
	r.Use(httpware.Recover(deps.Log))
	r.Use(httpware.Logging(deps.Log))
	r.Use(httpware.BypassForStreaming(chimiddleware.Timeout(60 * time.Second)))
	// Local dev on any port, every platform subdomain, plus the ALLOWED_ORIGINS list.
	corsOrigins := []string{
		"http://localhost", "http://localhost:*", "https://localhost:*", "http://127.0.0.1:*",
		"https://*.codevertexafrica.com",
	}
	for _, o := range strings.Split(deps.AllowedOrigins, ",") {
		if o = strings.TrimSpace(o); o != "" {
			corsOrigins = append(corsOrigins, o)
		}
	}
	r.Use(httpware.CORS(httpware.StandardCORS(corsOrigins)))
	r.Use(VisibleErrors) // a platform's reason must reach the page, which a 502 does not
	// Per-IP abuse limit (marketflow-api had none); after CORS so 429s carry CORS headers.
	if deps.Limiter != nil {
		r.Use(deps.Limiter.Middleware(ratelimit.IPKey, 300, time.Minute))
	}
	// Per-endpoint public limits (Sprint 7 #61): each group of public routes has its own counter,
	// so a scraper hammering profile pages cannot use up a webhook sender's allowance or the
	// other way round.
	readLimit := perIP(deps.Limiter, "public-reads", deps.PublicLimits.Reads)
	hookLimit := perIP(deps.Limiter, "public-webhooks", deps.PublicLimits.Webhooks)

	// Base URL redirects to Swagger docs
	r.Get("/", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/v1/docs/", http.StatusMovedPermanently)
	})

	// Health and metrics
	if deps.HealthHandler != nil {
		r.Get("/healthz", deps.HealthHandler)
	}
	if deps.MetricsHandler != nil {
		r.Method("GET", "/metrics", deps.MetricsHandler)
	}
	if deps.TenantExport != nil {
		r.Get("/api/v1/s2s/tenant-export", deps.TenantExport.ServeHTTP)
	}

	// Swagger UI and OpenAPI spec
	r.Get("/v1/docs/*", SwaggerUI)
	r.Get("/api/v1/openapi.json", OpenAPIJSON)

	r.Route("/api/v1", func(r chi.Router) {
		// JSON bodies over 1 MB are answered 413 before any handler reads them (audit M3).
		r.Use(LimitJSONBody)
		// Protected routes (require JWT)
		r.Group(func(r chi.Router) {
			if deps.RequireAuthHandler != nil {
				r.Use(deps.RequireAuthHandler)
			}
			r.Use(tenantCheck(deps, ""))
			// Subscription enforcement — mutations only (GET/HEAD/OPTIONS pass through).
			// Uniform 7-day grace for EXPIRED tenants.
			r.Use(authclient.RequireActiveSubscriptionForMutationsWithGrace(7))
			// Module gate: block the WHOLE marketflow module (reads and writes alike) for a
			// tenant whose plan never included it. Safe at this top level — marketflow-ui has no
			// service-level /auth/me, it uses SSO's own /api/v1/auth/me directly for bootstrap.
			r.Use(authclient.RequireServiceAccess("marketflow"))
			// Mutations-only annual support-fee gate for a perpetual/one-time-license tenant
			// (e.g. boi-enterprises on POWERSUITE_DUKA_GOLD_ONE_TIME, which already includes
			// marketflow from Tier 1) whose support fee has gone unpaid past its 7-day grace
			// window — independent axis from the subscription gate above. No-ops for every
			// tenant without a support-fee obligation at all.
			r.Use(authclient.RequireSupportFeeCurrentForMutations(7))

			if deps.TenantSyncer != nil {
				r.Use(func(next http.Handler) http.Handler {
					return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						claims, _ := authclient.ClaimsFromContext(r.Context())
						slug := r.Header.Get("X-Tenant-Slug")
						if slug == "" && claims != nil {
							slug = claims.GetTenantSlug()
						}
						var resolved uuid.UUID
						var syncErr error
						if slug != "" {
							resolved, syncErr = deps.TenantSyncer.SyncTenant(r.Context(), slug)
						}
						// A value that is not a UUID ("undefined", a slug) is as good as none.
						sent := r.Header.Get("X-Tenant-ID")
						if sent != "" {
							if _, err := uuid.Parse(sent); err != nil {
								r.Header.Del("X-Tenant-ID")
							}
						}
						// Handlers read the tenant from X-Tenant-ID. Clients that send only the slug
						// (the UI for platform owners, or a page whose URL slug differs from the
						// stored one) used to get 400 "missing X-Tenant-ID". Fill it in: a tenant
						// user's own tenant from the token (never one named by a header), and the
						// slug's tenant for platform owners and service keys, who act for any tenant.
						// A tenant user always acts for the tenant in their token. Handlers trust this
						// header, so a tenant ID a tenant user sends is overwritten, never kept: keeping
						// it let a member of one tenant read and write another tenant's contacts.
						// A tenant's own App key is the same (2026-12-24): auth gives every App key
						// IsService, but only platform Apps (the shared internal service key included)
						// carry superuser, so IsPlatformOwner is what lets a caller act for any tenant.
						if claims != nil && !claims.IsPlatformOwner && claims.TenantID != "" {
							r.Header.Set("X-Tenant-ID", claims.TenantID)
						}
						if r.Header.Get("X-Tenant-ID") == "" {
							switch {
							case resolved != uuid.Nil:
								r.Header.Set("X-Tenant-ID", resolved.String())
							default:
								// Nothing to act for: the handler answers 400. Logged with enough to
								// tell why, and no personal data.
								if deps.Log != nil {
									deps.Log.Warn("no tenant resolved for request",
										zap.String("path", r.URL.Path), zap.String("slug", slug),
										zap.Bool("sent_tenant_id", sent != ""), zap.Bool("has_claims", claims != nil),
										zap.Bool("claims_tenant", claims != nil && claims.TenantID != ""),
										zap.Bool("platform_owner", claims != nil && claims.IsPlatformOwner),
										zap.NamedError("sync_error", syncErr))
								}
							}
						}
						next.ServeHTTP(w, r)
					})
				})
			}

			if deps.CallerSync != nil {
				r.Use(deps.CallerSync)
			}
			if deps.WriteGate != nil {
				r.Use(deps.WriteGate)
			}

			// The outlet picked, or held: reads are narrowed to it and new records tagged with it.
			if deps.OutletView != nil {
				r.Use(deps.OutletView)
			}

			// The caller's own MarketFlow role, for the UI's menu and buttons.
			if deps.MyAccess != nil {
				r.Get("/me/access", deps.MyAccess)
			}

			// Lead management
			r.Route("/leads", func(r chi.Router) {
				// max_leads is held in the lead service (leads.LeadLimit), for every path at once: a
				// lead entered by hand is refused at the limit, the others follow plan.max_leads.mode.
				r.With(deps.TrackLeadCreated).Post("/", deps.LeadHandlers.Create)
				r.Get("/", deps.LeadHandlers.List)
				r.Get("/export", deps.LeadHandlers.Export)
				r.Get("/{id}", deps.LeadHandlers.Get)
				r.Put("/{id}", deps.LeadHandlers.Update)
				if deps.LeadHandlers.StopAutomation != nil {
					r.Post("/{id}/stop-automation", deps.LeadHandlers.StopAutomation)
				}
				r.Delete("/{id}", deps.LeadHandlers.Delete)
				if deps.LeadHandlers.DeletePermanent != nil {
					r.Delete("/{id}/permanent", deps.LeadHandlers.DeletePermanent)
				}
			})

			// Presence profile (growth plan Phase 7)
			if deps.Presence.Get != nil {
				r.Route("/presence", func(r chi.Router) {
					r.Get("/", deps.Presence.Get)
					r.Post("/check", deps.Presence.Check)
					r.Post("/push", deps.Presence.Push)
					r.Post("/bios/draft", deps.Presence.DraftBios)
					r.Put("/bios/{length}", deps.Presence.ApproveBio)
					r.Put("/autosync", deps.Presence.SetAutosync)
					r.Get("/google", deps.Presence.Google)
					r.Post("/google/check", deps.Presence.GoogleCheck)
					r.Put("/google/holidays", deps.Presence.GoogleHoliday)
					r.Put("/google/weekly-post", deps.Presence.SetWeeklyPost)
				})
			}

			// Contact management
			r.Route("/contacts", func(r chi.Router) {
				r.With(planRoom("max_contacts")).Post("/", deps.ContactHandlers.Create)
				r.Get("/", deps.ContactHandlers.List)
				if deps.ContactHandlers.BulkImport != nil {
					// The import itself stops at max_contacts and says how many rows went in.
					r.Post("/bulk-import", deps.ContactHandlers.BulkImport)
				}
				if deps.ContactHandlers.Merge != nil {
					r.Post("/merge", deps.ContactHandlers.Merge)
				}
				if deps.ConsentReconfirm.Preview != nil {
					r.Get("/consent-reconfirm", deps.ConsentReconfirm.Preview)
					r.Post("/consent-reconfirm/start", deps.ConsentReconfirm.Start)
				}
				r.Get("/{id}", deps.ContactHandlers.Get)
				r.Put("/{id}", deps.ContactHandlers.Update)
				r.Delete("/{id}", deps.ContactHandlers.Delete)
				if deps.ContactHandlers.IdentityStart != nil {
					// Changing the shared email or phone needs a code sent to the new detail.
					r.Post("/{id}/identity/start", deps.ContactHandlers.IdentityStart)
					r.Post("/{id}/identity/confirm", deps.ContactHandlers.IdentityConfirm)
				}
				if deps.ContactHandlers.Get360 != nil {
					r.Get("/{id}/360", deps.ContactHandlers.Get360)
				}
				if deps.CustomerRecap.ContactPreview != nil {
					// What the contact's Year in Review link would show (customer_year_recap).
					r.With(planFeature("customer_year_recap")).Get("/{id}/year-in-review", deps.CustomerRecap.ContactPreview)
				}
			})

			// Knowledge base management
			r.Route("/knowledge", func(r chi.Router) {
				r.With(planFeature("knowledge_base")).Post("/entries", deps.KnowledgeHandlers.CreateEntry)
				r.Get("/entries", deps.KnowledgeHandlers.ListEntries)
				r.With(planFeature("knowledge_base")).Post("/entries/import", deps.KnowledgeHandlers.ImportCSV)
				r.Get("/entries/{id}", deps.KnowledgeHandlers.GetEntry)
				r.Put("/entries/{id}", deps.KnowledgeHandlers.UpdateEntry)
				r.Delete("/entries/{id}", deps.KnowledgeHandlers.DeleteEntry)
				if deps.KnowledgeHandlers.ApproveSuggestion != nil {
					r.Post("/entries/{id}/approve", deps.KnowledgeHandlers.ApproveSuggestion)
					r.Post("/entries/{id}/reject", deps.KnowledgeHandlers.RejectSuggestion)
				}
			})

			// Campaign management: a create needs a campaigns feature and room under max_campaigns.
			r.Route("/campaigns", func(r chi.Router) {
				r.With(planFeature("basic_campaigns", "unlimited_campaigns"), planRoom("max_campaigns"), deps.TrackCampaignCreated).Post("/", deps.CampaignHandlers.Create)
				r.Get("/", deps.CampaignHandlers.List)
				// What the Year in Review send dialog may offer (season, channels).
				if deps.CampaignHandlers.RecapOptions != nil {
					r.With(planFeature("customer_year_recap")).Get("/year-in-review", deps.CampaignHandlers.RecapOptions)
				}
				r.Get("/{id}", deps.CampaignHandlers.Get)
				r.Put("/{id}", deps.CampaignHandlers.Update)
				r.Delete("/{id}", deps.CampaignHandlers.Delete)
				if deps.CampaignHandlers.DeletePermanent != nil {
					r.Delete("/{id}/permanent", deps.CampaignHandlers.DeletePermanent)
				}
				r.Post("/{id}/pause", deps.CampaignHandlers.Pause)
				r.Post("/{id}/resume", deps.CampaignHandlers.Resume)
			})

			// Bulk SMS for a campaign — tenant + campaign in the path so POS/admin
			// callers can target a CRM segment without relying on header context.
			r.Route("/{tenantID}/campaigns/{campaignID}", func(r chi.Router) {
				r.With(tenantCheck(deps, "tenantID")).Post("/send-sms", deps.CampaignHandlers.SendSMS)
				// The customers' Year in Review links: the same broadcast hand-off, on the
				// customer_year_recap feature; the engine spends the channel credits.
				if deps.CampaignHandlers.SendRecap != nil {
					r.With(tenantCheck(deps, "tenantID"), planFeature("customer_year_recap")).Post("/send-recap", deps.CampaignHandlers.SendRecap)
				}
			})

			// Funnel management
			r.Route("/funnels", func(r chi.Router) {
				r.With(planFeature("funnel_builder"), planRoom("max_funnels")).Post("/", deps.FunnelHandlers.Create)
				r.Get("/", deps.FunnelHandlers.List)
				r.Get("/{id}", deps.FunnelHandlers.Get)
				r.Put("/{id}", deps.FunnelHandlers.Update)
				r.Delete("/{id}", deps.FunnelHandlers.Delete)
				if deps.FunnelHandlers.Purge != nil {
					r.Delete("/{id}/permanent", deps.FunnelHandlers.Purge)
				}
				r.Post("/{id}/publish", deps.FunnelHandlers.Publish)
				r.Get("/{id}/analytics", deps.FunnelHandlers.Analytics)
			})

			// Nurture sequence management
			r.Route("/sequences", func(r chi.Router) {
				r.With(planFeature("email_sequences"), planRoom("max_sequences")).Post("/", deps.SequenceHandlers.Create)
				r.Get("/", deps.SequenceHandlers.List)
				r.Get("/{id}", deps.SequenceHandlers.Get)
				r.Put("/{id}", deps.SequenceHandlers.Update)
				r.Delete("/{id}", deps.SequenceHandlers.Delete)
				r.Get("/{id}/analytics", deps.SequenceHandlers.Analytics)
			})

			// Scheduled meeting management
			r.Route("/meetings", func(r chi.Router) {
				r.Post("/", deps.MeetingHandlers.Create)
				r.Get("/", deps.MeetingHandlers.List)
				if deps.MeetingHandlers.Availability != nil {
					r.Get("/availability", deps.MeetingHandlers.Availability)
				}
				if deps.MeetingHandlers.ListBlocks != nil {
					r.Get("/blocks", deps.MeetingHandlers.ListBlocks)
					r.Post("/blocks", deps.MeetingHandlers.CreateBlock)
					r.Delete("/blocks/{blockId}", deps.MeetingHandlers.DeleteBlock)
				}
				r.Get("/{id}", deps.MeetingHandlers.Get)
				r.Put("/{id}", deps.MeetingHandlers.Update)
				if deps.MeetingHandlers.Reschedule != nil {
					r.Post("/{id}/reschedule", deps.MeetingHandlers.Reschedule)
				}
				if deps.MeetingHandlers.Delete != nil {
					r.Delete("/{id}", deps.MeetingHandlers.Delete)
				}
			})
			if deps.MeetingHandlers.GetBookingSettings != nil {
				r.Get("/tenant/booking", deps.MeetingHandlers.GetBookingSettings)
				r.Put("/tenant/booking", deps.MeetingHandlers.PutBookingSettings)
			}

			// Search terms, the Business Profile and Google reviews (growth plan Phase 6).
			mountSEO(r, deps.SEOHandlers, planFeature)

			// Testimonial CRUD — rendered on the public /p/{slug} page.
			// Tenant profile settings (FBO branding, phone, bio, distribID)
			r.Route("/tenant/profile", func(r chi.Router) {
				r.Get("/", deps.TenantProfileHandlers.Get)
				r.Patch("/", deps.TenantProfileHandlers.Update)
				if deps.TenantProfileHandlers.BusinessTypes != nil {
					r.Get("/business-types", deps.TenantProfileHandlers.BusinessTypes)
				}
				if deps.TenantProfileHandlers.LeadFilter != nil {
					r.Get("/lead-filter", deps.TenantProfileHandlers.LeadFilter)
				}
				if deps.TenantProfileHandlers.LeadResponse != nil {
					r.Get("/lead-response", deps.TenantProfileHandlers.LeadResponse)
				}
				if deps.TenantProfileHandlers.LeadScoring != nil {
					r.Get("/lead-scoring", deps.TenantProfileHandlers.LeadScoring)
					r.Put("/lead-scoring", deps.TenantProfileHandlers.PutLeadScoring)
					r.Delete("/lead-scoring", deps.TenantProfileHandlers.ResetLeadScoring)
				}
				if deps.TenantProfileHandlers.RunAds != nil {
					r.Get("/run-ads", deps.TenantProfileHandlers.RunAds)
				}
				if deps.TenantProfileHandlers.KESRate != nil {
					r.Get("/kes-rate", deps.TenantProfileHandlers.KESRate)
				}
				if deps.TenantProfileHandlers.Sources != nil {
					r.Get("/sources", deps.TenantProfileHandlers.Sources)
					r.Post("/sources/{key}/sync", deps.TenantProfileHandlers.SyncSource)
				}
			})

			// Tenant team member management
			if deps.TenantMemberHandlers.List != nil {
				r.Route("/tenant/members", func(r chi.Router) {
					r.Get("/", deps.TenantMemberHandlers.List)
					r.Post("/invite", deps.TenantMemberHandlers.Invite)
					r.Put("/{userId}", deps.TenantMemberHandlers.UpdateRole)
					r.Delete("/{userId}", deps.TenantMemberHandlers.Remove)
				})
			}

			r.Route("/testimonials", func(r chi.Router) {
				r.Get("/", deps.TestimonialHandlers.List)
				// Testimonials are a Lite feature (subscriptions psCRMBlock tier 2): adding or
				// publishing one follows the plan; a downgraded business still edits and removes
				// what it has.
				r.With(planFeature("testimonials")).Post("/", deps.TestimonialHandlers.Create)
				r.Patch("/{id}", deps.TestimonialHandlers.Update)
				r.Delete("/{id}", deps.TestimonialHandlers.Delete)
				if deps.TestimonialHandlers.Approve != nil {
					r.With(planFeature("testimonials")).Post("/{id}/approve", deps.TestimonialHandlers.Approve)
					r.Post("/{id}/reject", deps.TestimonialHandlers.Reject)
				}
				if deps.TestimonialHandlers.Video != nil {
					r.Post("/{id}/video", deps.TestimonialHandlers.Video)
				}
			})

			// Dashboard aggregates for the tenant dashboard UI.
			r.Route("/analytics", func(r chi.Router) {
				r.Get("/dashboard", deps.AnalyticsHandlers.Dashboard)
				r.Get("/audit", deps.AnalyticsHandlers.TenantAudit)
				r.Get("/campaigns/{id}", deps.AnalyticsHandlers.CampaignMetrics)
				r.Get("/sequences/{id}", deps.AnalyticsHandlers.SequenceMetrics)
				r.Get("/profile", deps.AnalyticsHandlers.ProfileMetrics)
				// Sprint 7 #54 and #51: campaign return, and the whole report as PDF, CSV or Excel.
				if deps.AnalyticsHandlers.ROI != nil {
					r.Get("/roi", deps.AnalyticsHandlers.ROI)
				}
				if deps.AnalyticsHandlers.Report != nil {
					r.Get("/report", deps.AnalyticsHandlers.Report)
				}
				// The business's Year in Review across POS and online orders (year_recap is on
				// every plan).
				if deps.CustomerRecap.BusinessView != nil {
					r.With(planFeature("year_recap")).Get("/year-in-review", deps.CustomerRecap.BusinessView)
				}
			})

			// Per-tenant integration OAuth flows. authorize returns the
			// provider auth URL; the callbacks are public routes (below).
			r.Route("/integrations", func(r chi.Router) {
				r.Get("/available", deps.IntegrationsHandlers.AvailableIntegrations)
				// A new connection needs room under max_integrations; a reconnect passes.
				r.With(planIntegration("google")).Get("/google/authorize", deps.IntegrationsHandlers.GoogleAuthorize)
				r.Put("/google/business-hours", deps.IntegrationsHandlers.UpdateGoogleCalendarBusinessHours)
				r.With(planIntegration("meta")).Get("/meta/authorize", deps.IntegrationsHandlers.MetaAuthorize)
				r.With(planIntegration("tiktok")).Get("/tiktok/authorize", deps.IntegrationsHandlers.TikTokAuthorize)
				if deps.IntegrationsHandlers.TikTokCreatorAuthorize != nil {
					r.With(planIntegration("tiktok-creator")).Get("/tiktok-creator/authorize", deps.IntegrationsHandlers.TikTokCreatorAuthorize)
					r.With(planIntegration("tiktok-accounts")).Get("/tiktok-accounts/authorize", deps.IntegrationsHandlers.TikTokBusinessAuthorize)
					// Every TikTok connection in one run; each step checks the plan itself.
					r.Get("/tiktok-all/authorize", deps.IntegrationsHandlers.TikTokConnectAll)
				}
				if deps.IntegrationsHandlers.YouTubeAuthorize != nil {
					r.With(planIntegration("youtube")).Get("/youtube/authorize", deps.IntegrationsHandlers.YouTubeAuthorize)
				}
				if deps.IntegrationsHandlers.GoogleAdsAuthorize != nil {
					r.With(planIntegration("google-ads")).Get("/google-ads/authorize", deps.IntegrationsHandlers.GoogleAdsAuthorize)
				}
				// Search Console: every plan (sitemap and indexing, decision 272).
				if deps.IntegrationsHandlers.SearchConsoleAuthorize != nil {
					r.Get("/search-console/authorize", deps.IntegrationsHandlers.SearchConsoleAuthorize)
				}
				// Google Business Profile: every plan, like Search Console (owner 2026-12-20).
				if deps.IntegrationsHandlers.GoogleBusinessAuthorize != nil {
					r.Get("/google-business/authorize", deps.IntegrationsHandlers.GoogleBusinessAuthorize)
					r.Get("/google-business/locations", deps.IntegrationsHandlers.GoogleBusinessLocations)
					r.Put("/google-business/location", deps.IntegrationsHandlers.GoogleBusinessChooseLocation)
				}
				r.Get("/", deps.IntegrationsHandlers.ListTenant)
				if deps.IntegrationsHandlers.SetPageWebsite != nil {
					r.Post("/facebook-pages/{id}/website", deps.IntegrationsHandlers.SetPageWebsite)
				}
				r.Delete("/{provider}", deps.IntegrationsHandlers.DisconnectTenant)
			})

			// Short link management (authenticated)
			r.Route("/short-links", func(r chi.Router) {
				r.With(planFeature("shortlinks")).Post("/", deps.ShortLinkHandlers.Create)
				r.Get("/", deps.ShortLinkHandlers.List)
			})

			// CRM: Deal management
			if deps.DealHandlers.Create != nil {
				r.Route("/deals", func(r chi.Router) {
					r.With(planFeature("deal_pipeline")).Post("/", deps.DealHandlers.Create)
					r.Get("/", deps.DealHandlers.List)
					if deps.DealHandlers.PriceOptions != nil {
						r.Get("/price-options", deps.DealHandlers.PriceOptions)
					}
					if deps.DealHandlers.Totals != nil {
						r.Get("/totals", deps.DealHandlers.Totals)
					}
					r.Get("/{id}", deps.DealHandlers.Get)
					r.Put("/{id}", deps.DealHandlers.Update)
					r.Delete("/{id}", deps.DealHandlers.Delete)
					r.Post("/{id}/move", deps.DealHandlers.Move)
					r.Post("/{id}/won", deps.DealHandlers.MarkWon)
					r.Post("/{id}/lost", deps.DealHandlers.MarkLost)
				})
			}

			// CRM: Pipeline management
			if deps.PipelineHandlers.Create != nil {
				r.Route("/pipelines", func(r chi.Router) {
					r.Post("/", deps.PipelineHandlers.Create)
					r.Get("/", deps.PipelineHandlers.List)
					r.Get("/{id}", deps.PipelineHandlers.Get)
					r.Put("/{id}", deps.PipelineHandlers.Update)
					r.Delete("/{id}", deps.PipelineHandlers.Delete)
					r.Post("/{id}/stages", deps.PipelineHandlers.CreateStage)
					r.Put("/{id}/stages/{stageId}", deps.PipelineHandlers.UpdateStage)
					r.Delete("/{id}/stages/{stageId}", deps.PipelineHandlers.DeleteStage)
				})
			}

			// CRM: Account management
			if deps.AccountHandlers.Create != nil {
				r.Route("/accounts", func(r chi.Router) {
					r.Post("/", deps.AccountHandlers.Create)
					r.Get("/", deps.AccountHandlers.List)
					r.Get("/{id}", deps.AccountHandlers.Get)
					r.Put("/{id}", deps.AccountHandlers.Update)
					r.Delete("/{id}", deps.AccountHandlers.Delete)
					r.Get("/{id}/contacts", deps.AccountHandlers.ListContacts)
				})
			}

			// CRM: Activity timeline
			if deps.ActivityHandlers.Log != nil {
				r.Route("/activities", func(r chi.Router) {
					r.Post("/", deps.ActivityHandlers.Log)
					r.Get("/", deps.ActivityHandlers.GetTimeline)
				})
				r.Get("/leads/{id}/timeline", deps.ActivityHandlers.LeadTimeline)
				r.Get("/contacts/{id}/timeline", deps.ActivityHandlers.ContactTimeline)
				r.Get("/deals/{id}/timeline", deps.ActivityHandlers.DealTimeline)
			}

			// CRM: Task management
			if deps.TaskHandlers.Create != nil {
				r.Route("/tasks", func(r chi.Router) {
					r.Post("/", deps.TaskHandlers.Create)
					r.Get("/", deps.TaskHandlers.List)
					r.Get("/{id}", deps.TaskHandlers.Get)
					r.Put("/{id}", deps.TaskHandlers.Update)
					r.Delete("/{id}", deps.TaskHandlers.Delete)
					r.Post("/{id}/complete", deps.TaskHandlers.Complete)
				})
			}

			// CRM: Custom fields
			if deps.CustomFieldHandlers.CreateDef != nil {
				r.Route("/custom-fields", func(r chi.Router) {
					r.Post("/defs", deps.CustomFieldHandlers.CreateDef)
					r.Get("/defs", deps.CustomFieldHandlers.ListDefs)
					r.Put("/defs/{id}", deps.CustomFieldHandlers.UpdateDef)
					r.Delete("/defs/{id}", deps.CustomFieldHandlers.DeleteDef)
				})
				r.Get("/leads/{id}/custom-fields", deps.CustomFieldHandlers.GetLeadValues)
				r.Put("/leads/{id}/custom-fields", deps.CustomFieldHandlers.SetLeadValues)
				r.Get("/contacts/{id}/custom-fields", deps.CustomFieldHandlers.GetContactValues)
				r.Put("/contacts/{id}/custom-fields", deps.CustomFieldHandlers.SetContactValues)
				r.Get("/deals/{id}/custom-fields", deps.CustomFieldHandlers.GetDealValues)
				r.Put("/deals/{id}/custom-fields", deps.CustomFieldHandlers.SetDealValues)
			}

			// CRM: Custom agents
			if deps.CustomAgentHandlers.Create != nil {
				if deps.CustomAgentHandlers.Templates != nil {
					r.Get("/agents/templates", deps.CustomAgentHandlers.Templates)
					r.Post("/agents/templates/{id}/hire", deps.CustomAgentHandlers.HireTemplate)
				}
				if deps.CustomAgentHandlers.GetAutoPublish != nil {
					r.Get("/agents/autopilot/auto-publish", deps.CustomAgentHandlers.GetAutoPublish)
					r.Put("/agents/autopilot/auto-publish", deps.CustomAgentHandlers.PutAutoPublish)
				}
				if deps.CustomAgentHandlers.GetAutopilotPlan != nil {
					r.Get("/agents/autopilot/plan", deps.CustomAgentHandlers.GetAutopilotPlan)
				}
				if deps.CustomAgentHandlers.AutopilotPosts != nil {
					r.Get("/agents/autopilot/posts", deps.CustomAgentHandlers.AutopilotPosts)
					r.Post("/agents/autopilot/posts/{id}/veto", deps.CustomAgentHandlers.AutopilotVeto)
					if deps.CustomAgentHandlers.AutopilotVetoJob != nil {
						r.Post("/agents/autopilot/posts/{id}/jobs/{job_id}/veto", deps.CustomAgentHandlers.AutopilotVetoJob)
					}
				}
				if deps.CustomAgentHandlers.ListProposals != nil {
					r.Get("/agents/proposals", deps.CustomAgentHandlers.ListProposals)
					r.Post("/agents/proposals/{id}/approve", deps.CustomAgentHandlers.ApproveProposal)
					r.Post("/agents/proposals/{id}/dismiss", deps.CustomAgentHandlers.DismissProposal)
				}
				r.Route("/agents/custom", func(r chi.Router) {
					r.Post("/", deps.CustomAgentHandlers.Create)
					if deps.CustomAgentHandlers.PutPlanner != nil {
						r.Put("/{id}/planner", deps.CustomAgentHandlers.PutPlanner)
					}
					r.Get("/", deps.CustomAgentHandlers.List)
					r.Get("/{id}", deps.CustomAgentHandlers.Get)
					r.Put("/{id}", deps.CustomAgentHandlers.Update)
					r.Delete("/{id}", deps.CustomAgentHandlers.Delete)
					r.Get("/{id}/runs", deps.CustomAgentHandlers.ListRuns)
					if deps.CustomAgentHandlers.PutAutopilot != nil {
						r.Put("/{id}/autopilot", deps.CustomAgentHandlers.PutAutopilot)
						r.Post("/{id}/autopilot/rollback", deps.CustomAgentHandlers.RollbackAutopilot)
						r.Get("/{id}/autopilot/dry-run", deps.CustomAgentHandlers.DryRunAutopilot)
					}
					if deps.CustomAgentHandlers.AutopilotDashboard != nil {
						r.Get("/{id}/autopilot/dashboard", deps.CustomAgentHandlers.AutopilotDashboard)
					}
					if deps.CustomAgentHandlers.TriggerRun != nil {
						r.Post("/{id}/run", deps.CustomAgentHandlers.TriggerRun)
					}
				})
			}

			// Onboarding: setup checklist and a brand context draft (nothing saved by the draft).
			if deps.OnboardingHandlers.Checklist != nil {
				r.Get("/tenant/onboarding", deps.OnboardingHandlers.Checklist)
				r.Post("/tenant/onboarding/dismiss", deps.OnboardingHandlers.Dismiss)
				if deps.OnboardingHandlers.MarkStep != nil {
					r.Post("/tenant/onboarding/steps/{key}/done", deps.OnboardingHandlers.MarkStep)
				}
				r.Get("/tenant/marketing-context/draft", deps.OnboardingHandlers.Draft)
			}

			// Brand images: the tenant's own pictures for posters and video ads. Only the tenant in
			// the checked header is ever read or changed.
			if deps.BrandImageHandlers.List != nil {
				r.Get("/tenant/brand-images", deps.BrandImageHandlers.List)
				r.Post("/tenant/brand-images", deps.BrandImageHandlers.Upload)
				r.Delete("/tenant/brand-images/{id}", deps.BrandImageHandlers.Delete)
				if deps.BrandImageHandlers.Update != nil {
					r.Patch("/tenant/brand-images/{id}", deps.BrandImageHandlers.Update)
				}
				if deps.BrandImageHandlers.ListFaces != nil {
					r.Get("/tenant/brand-faces", deps.BrandImageHandlers.ListFaces)
					r.Put("/tenant/brand-faces", deps.BrandImageHandlers.SwitchFaces)
					r.Post("/tenant/brand-faces", deps.BrandImageHandlers.AddFace)
					r.Delete("/tenant/brand-faces/{id}", deps.BrandImageHandlers.RemoveFace)
				}
				if deps.BrandImageHandlers.ImportSite != nil {
					r.Post("/tenant/brand-images/import-site", deps.BrandImageHandlers.ImportSite)
				}
			}

			// Marketing OS: brand context and team member overrides. The tenant
			// header is checked against the token by the group's tenant check.
			if deps.MarketingOSHandlers.GetBrandContext != nil {
				r.Get("/tenant/marketing-context", deps.MarketingOSHandlers.GetBrandContext)
				r.Put("/tenant/marketing-context", deps.MarketingOSHandlers.PutBrandContext)
				r.Get("/agents/team", deps.MarketingOSHandlers.ListTeam)
				if deps.MarketingOSHandlers.SetupTeam != nil {
					r.Post("/agents/team/setup", deps.MarketingOSHandlers.SetupTeam)
				}
				if deps.MarketingOSHandlers.ListTeamRuns != nil {
					r.Get("/agents/team/runs", deps.MarketingOSHandlers.ListTeamRuns)
				}
				r.Put("/agents/team/{key}", deps.MarketingOSHandlers.PutTeamMember)
				r.Get("/tenant/os-settings", deps.MarketingOSHandlers.GetSettings)
				r.Put("/tenant/os-settings", deps.MarketingOSHandlers.PutSettings)
				if deps.MarketingOSHandlers.FindComplaints != nil {
					r.Post("/tenant/market-research/complaints", deps.MarketingOSHandlers.FindComplaints)
				}
				if deps.MarketingOSHandlers.GetResearch != nil {
					r.Get("/tenant/market-research", deps.MarketingOSHandlers.GetResearch)
				}
				if deps.MarketingOSHandlers.PutCompetitorDomain != nil {
					r.Put("/tenant/market-research/domain", deps.MarketingOSHandlers.PutCompetitorDomain)
				}
				if deps.MarketingOSHandlers.PutPlay != nil {
					r.Put("/tenant/market-research/plays/{id}", deps.MarketingOSHandlers.PutPlay)
				}
				if deps.MarketingOSHandlers.TodayPrompts != nil {
					r.Get("/tenant/today-prompts", deps.MarketingOSHandlers.TodayPrompts)
				}
				if deps.MarketingOSHandlers.ListBrandSuggestions != nil {
					r.Get("/tenant/marketing-context/suggestions", deps.MarketingOSHandlers.ListBrandSuggestions)
					r.Post("/tenant/marketing-context/suggestions/{id}/approve", deps.MarketingOSHandlers.ApproveBrandSuggestion)
					r.Post("/tenant/marketing-context/suggestions/{id}/dismiss", deps.MarketingOSHandlers.DismissBrandSuggestion)
				}
			}

			// Creative Studio: briefs and the poster versions made from them.
			if deps.CreativeHandlers.ListBriefs != nil {
				r.Route("/creative", func(r chi.Router) {
					r.Get("/briefs", deps.CreativeHandlers.ListBriefs)
					r.Get("/offerings", deps.CreativeHandlers.SearchOfferings)
					if deps.CreativeHandlers.AdTemplates != nil {
						r.Get("/ad-templates", deps.CreativeHandlers.AdTemplates)
					}
					if deps.CreativeHandlers.VideoDefaults != nil {
						r.Get("/video-defaults", deps.CreativeHandlers.VideoDefaults)
					}
					r.Post("/briefs", deps.CreativeHandlers.CreateBrief)
					if deps.CreativeHandlers.StartUpload != nil {
						r.Post("/uploads", deps.CreativeHandlers.StartUpload)
						r.Get("/uploads", deps.CreativeHandlers.ListUploads)
						if deps.CreativeHandlers.InputSpace != nil {
							r.Get("/inputs", deps.CreativeHandlers.InputSpace)
							r.Put("/inputs/{kind}/{id}/keep", deps.CreativeHandlers.KeepInput)
						}
					}
					if deps.CreativeHandlers.PreviewSettings != nil {
						r.Get("/preview-settings", deps.CreativeHandlers.PreviewSettings)
						r.Put("/preview-settings", deps.CreativeHandlers.PreviewSettings)
						r.Post("/uploads/{id}/complete", deps.CreativeHandlers.CompleteUpload)
					}
					if deps.CreativeHandlers.TeaserSeries != nil {
						r.Post("/teaser-series", deps.CreativeHandlers.TeaserSeries)
					}
					if deps.CreativeHandlers.StorySeries != nil {
						r.Post("/story-series", deps.CreativeHandlers.StorySeries)
					}
					r.Get("/briefs/{id}", deps.CreativeHandlers.GetBrief)
					if deps.CreativeHandlers.SeriesBoard != nil {
						r.Get("/briefs/{id}/series", deps.CreativeHandlers.SeriesBoard)
					}
					r.Put("/briefs/{id}", deps.CreativeHandlers.UpdateBrief)
					if deps.CreativeHandlers.DeleteBrief != nil {
						r.Delete("/briefs/{id}", deps.CreativeHandlers.DeleteBrief)
					}
					if deps.CreativeHandlers.LeadPage != nil {
						r.Post("/briefs/{id}/lead-page", deps.CreativeHandlers.LeadPage)
					}
					if deps.CreativeHandlers.AssetCandidates != nil {
						r.Get("/briefs/{id}/assets", deps.CreativeHandlers.AssetCandidates)
						r.Post("/briefs/{id}/assets/find", deps.CreativeHandlers.FindMoreAssets)
					}
					if deps.CreativeHandlers.GenerateAssets != nil {
						r.Post("/briefs/{id}/assets/generate", deps.CreativeHandlers.GenerateAssets)
					}
					r.Post("/briefs/{id}/versions", deps.CreativeHandlers.CreateVersion)
					r.Post("/briefs/{id}/video-ads", deps.CreativeHandlers.CreateVideoAd)
					if deps.CreativeHandlers.TextCard != nil {
						r.Post("/briefs/{id}/text-card", deps.CreativeHandlers.TextCard)
					}
					r.Get("/versions/{id}", deps.CreativeHandlers.GetVersion)
					if deps.CreativeHandlers.DeleteVersion != nil {
						r.Delete("/versions/{id}", deps.CreativeHandlers.DeleteVersion)
					}
					r.Post("/versions/{id}/approve", deps.CreativeHandlers.Approve)
					r.Post("/versions/{id}/discard", deps.CreativeHandlers.Discard)
					if deps.CreativeHandlers.RestoreVersion != nil {
						r.Post("/versions/{id}/restore", deps.CreativeHandlers.RestoreVersion)
					}
					if deps.CreativeHandlers.Downloaded != nil {
						r.Post("/assets/{id}/downloaded", deps.CreativeHandlers.Downloaded)
					}
					if deps.CreativeHandlers.DownloadFile != nil {
						r.Get("/assets/{id}/file", deps.CreativeHandlers.DownloadFile)
					}
					r.Post("/versions/{id}/revise", deps.CreativeHandlers.Revise)
					if deps.CreativeHandlers.Correct != nil {
						r.Post("/versions/{id}/correct", deps.CreativeHandlers.Correct)
					}
					r.Post("/versions/{id}/extend", deps.CreativeHandlers.Extend)
					r.Post("/versions/{id}/motion", deps.CreativeHandlers.CreateMotion)
					if deps.CreativeHandlers.MotionIdea != nil {
						r.Post("/versions/{id}/motion-idea", deps.CreativeHandlers.MotionIdea)
					}
					r.Put("/versions/{id}/script", deps.CreativeHandlers.UpdateScript)
					r.Post("/versions/{id}/render", deps.CreativeHandlers.RenderVideoAd)
					if deps.CreativeHandlers.VideoBudget != nil {
						r.Post("/versions/{id}/budget", deps.CreativeHandlers.VideoBudget)
					}
					if deps.CreativeHandlers.RetryVideoAd != nil {
						r.Post("/versions/{id}/retry", deps.CreativeHandlers.RetryVideoAd)
					}
					if deps.CreativeHandlers.Redraw != nil {
						r.Post("/versions/{id}/redraw", deps.CreativeHandlers.Redraw)
					}
					r.Post("/versions/{id}/storyboard", deps.CreativeHandlers.MakeStoryboard)
					r.Post("/versions/{id}/storyboard/approve", deps.CreativeHandlers.ApproveStoryboard)
					r.Post("/versions/{id}/revision", deps.CreativeHandlers.ReviseVideoAd)
					if deps.CreativeHandlers.HookVariant != nil {
						r.Post("/versions/{id}/hook-variant", deps.CreativeHandlers.HookVariant)
					}
					if deps.CreativeHandlers.StoryCover != nil {
						r.Post("/briefs/{id}/story-cover", deps.CreativeHandlers.StoryCover)
					}
					if deps.CreativeHandlers.ChangeScene != nil {
						r.Post("/versions/{id}/scenes/{scene}/change", deps.CreativeHandlers.ChangeScene)
					}
					r.Get("/versions/{id}/quote", deps.CreativeHandlers.QuoteVideoAd)
					r.Get("/versions/{id}/caption-contacts", deps.CreativeHandlers.CaptionContacts)
					if deps.CreativeHandlers.PostPreset != nil {
						r.Post("/versions/{id}/post-preset", deps.CreativeHandlers.PostPreset)
					}
					r.Post("/versions/{id}/end-card-preview", deps.CreativeHandlers.RecomposeEndCard)
					r.Post("/versions/{id}/settings", deps.CreativeHandlers.ResetSettings)
					r.Post("/versions/{id}/review-link", deps.CreativeHandlers.CreateReviewLink)
					r.Delete("/versions/{id}/review-link", deps.CreativeHandlers.RevokeReviewLinks)
					if deps.CreativeHandlers.ListPPBApprovals != nil {
						r.Get("/ppb-approvals", deps.CreativeHandlers.ListPPBApprovals)
						r.Put("/ppb-approvals", deps.CreativeHandlers.SetPPBApproval)
						r.Get("/briefs/{id}/ppb-approval", deps.CreativeHandlers.BriefPPBApproval)
					}
					if deps.CreativeHandlers.ListShares != nil {
						r.Get("/shares", deps.CreativeHandlers.ListShares)
						r.Get("/shares/videos", deps.CreativeHandlers.ShareVideos)
						r.Get("/shares/{id}", deps.CreativeHandlers.GetShare)
						r.Post("/shares/requests", deps.CreativeHandlers.RequestShare)
						r.Post("/shares/offers", deps.CreativeHandlers.OfferShare)
						r.Post("/shares/codes", deps.CreativeHandlers.ShareCode)
						r.Post("/shares/{id}/approve", deps.CreativeHandlers.ApproveShare)
						r.Post("/shares/{id}/decline", deps.CreativeHandlers.DeclineShare)
						r.Post("/shares/{id}/revoke", deps.CreativeHandlers.RevokeShare)
					}
				})
			}

			// Paid ads on the client's own Meta ad account: accounts, quote, boost, paid, pause.
			if deps.AdsHandlers.Quote != nil {
				r.Route("/ads", func(r chi.Router) {
					r.Get("/accounts", deps.AdsHandlers.Accounts)
					if deps.AdsHandlers.BoostPreset != nil {
						r.Get("/boost-preset", deps.AdsHandlers.BoostPreset)
					}
					if deps.AdsHandlers.BoostAudience != nil {
						r.Get("/boost-audience", deps.AdsHandlers.BoostAudience)
					}
					if deps.AdsHandlers.AdAccounts != nil {
						r.Get("/ad-accounts", deps.AdsHandlers.AdAccounts)
						r.Put("/ad-accounts/{id}", deps.AdsHandlers.SetAdAccount)
					}
					r.Post("/accounts/kes", deps.AdsHandlers.CreateKES)
					r.Post("/quote", deps.AdsHandlers.Quote)
					if deps.AdsHandlers.BoostReview != nil {
						r.Post("/boost-review", deps.AdsHandlers.BoostReview)
						r.Get("/geo/cities", deps.AdsHandlers.GeoCities)
					}
					if deps.AdsHandlers.BudgetCheck != nil {
						r.Post("/budget-check", deps.AdsHandlers.BudgetCheck)
					}
					r.Post("/boosts", deps.AdsHandlers.Boost)
					if deps.AdsHandlers.BoostOTP != nil {
						r.Post("/boosts/otp", deps.AdsHandlers.BoostOTP)
					}
					r.Get("/boosts/{id}", deps.AdsHandlers.Get)
					r.Post("/boosts/{id}/paid", deps.AdsHandlers.ConfirmPaid)
					if deps.AdsHandlers.Retry != nil {
						r.Post("/boosts/{id}/retry", deps.AdsHandlers.Retry)
					}
					if deps.AdsHandlers.ChangeGoal != nil {
						r.Post("/boosts/{id}/goal", deps.AdsHandlers.ChangeGoal)
					}
					if deps.AdsHandlers.ChangeText != nil {
						r.Post("/boosts/{id}/text", deps.AdsHandlers.ChangeText)
					}
					r.Post("/boosts/{id}/pause", deps.AdsHandlers.Pause)
					if deps.AdsHandlers.Resume != nil {
						r.Post("/boosts/{id}/resume", deps.AdsHandlers.Resume)
						if deps.AdsHandlers.ResumeAd != nil {
							r.Post("/boosts/{id}/ads/{ad_id}/resume", deps.AdsHandlers.ResumeAd)
						}
					}
					if deps.AdsHandlers.Plan != nil {
						r.Post("/plan", deps.AdsHandlers.Plan)
						r.Post("/run", deps.AdsHandlers.Run)
						r.Post("/run/otp", deps.AdsHandlers.RunOTP)
						r.Post("/run/{id}/done", deps.AdsHandlers.RunDone)
					}
					if deps.AdsHandlers.GoogleAccounts != nil {
						r.Get("/google/accounts", deps.AdsHandlers.GoogleAccounts)
						r.Get("/google/accounts/{id}/campaigns", deps.AdsHandlers.GoogleCampaigns)
						r.Get("/google/accounts/{id}/conversion-actions", deps.AdsHandlers.GoogleConversionActions)
						r.Put("/google/accounts/{id}/conversion-actions", deps.AdsHandlers.GoogleSetMapping)
					}
					// The unified Campaigns list (owner 2026-11-29): every connected ad account.
					if deps.AdsHandlers.Campaigns != nil {
						r.Get("/campaigns", deps.AdsHandlers.Campaigns)
						r.Get("/campaigns/{platform}/{account}/{external}", deps.AdsHandlers.CampaignDetail)
						r.Post("/campaigns/{platform}/{account}/{external}/pause", deps.AdsHandlers.CampaignPause)
						r.Post("/campaigns/{platform}/{account}/{external}/resume", deps.AdsHandlers.CampaignResume)
						if deps.AdsHandlers.CampaignEnd != nil {
							r.Post("/campaigns/{platform}/{account}/{external}/end", deps.AdsHandlers.CampaignEnd)
						}
						if deps.AdsHandlers.CampaignBudget != nil {
							r.Get("/campaigns/{platform}/{account}/{external}/budget", deps.AdsHandlers.CampaignBudget)
							r.Post("/campaigns/{platform}/{account}/{external}/budget", deps.AdsHandlers.CampaignBudgetChange)
						}
					}
				})
			}

			// Ads account setup: a checklist per connected ad account and its owner-tapped fixes.
			if deps.AdsSetupHandlers.List != nil {
				if s := deps.AdsSetupHandlers; s.LibraryUsage != nil {
					r.Get("/library/usage", s.LibraryUsage)
				}
				r.Route("/ads-setup", func(r chi.Router) {
					if s := deps.AdsSetupHandlers; s.GoogleAssets != nil {
						r.Get("/google/assets", s.GoogleAssets)
						if s.GoogleCampaignSetup != nil {
							r.Get("/google/campaign-setup", s.GoogleCampaignSetup)
						}
						r.Get("/preferences", s.GetPreferences)
						r.Put("/preferences", s.PutPreferences)
					}
					r.Get("/", deps.AdsSetupHandlers.List)
					r.Get("/{id}", deps.AdsSetupHandlers.Get)
					r.Post("/{id}/fix", deps.AdsSetupHandlers.Fix)
					if s := deps.AdsSetupHandlers; s.Confirm != nil {
						r.Post("/{id}/confirm", s.Confirm)
					}
					// The auto-optimiser's log with Undo, and the approvals it waits for.
					if s := deps.AdsSetupHandlers; s.OptimiseLog != nil {
						r.Get("/optimise", s.OptimiseLog)
						r.Post("/optimise/{id}/undo", s.OptimiseUndo)
						r.Post("/optimise/{id}/approve", s.OptimiseApprove)
						r.Post("/optimise/{id}/dismiss", s.OptimiseDismiss)
						if s.OptimiseRetry != nil {
							r.Post("/optimise/{id}/retry", s.OptimiseRetry)
						}
						if s.OptimiseDelete != nil {
							r.Delete("/optimise/{id}", s.OptimiseDelete)
						}
						r.Post("/{id}/optimise-now", s.OptimiseNow)
						if s.VideoTest != nil {
							r.Post("/{id}/video-test", s.VideoTest)
						}
						if s.SetCampaignVideos != nil {
							r.Put("/{id}/campaign-videos", s.SetCampaignVideos)
						}
						if s.CampaignLeadPage != nil {
							r.Post("/{id}/campaigns/{campaign}/lead-page", s.CampaignLeadPage)
						}
					}
				})
			}

			// Social inbox: comments and DMs with intent tags, reply, handled, promote.
			if deps.InboxHandlers.List != nil {
				r.Route("/inbox", func(r chi.Router) {
					r.Get("/", deps.InboxHandlers.List)
					r.Post("/{id}/reply", deps.InboxHandlers.Reply)
					r.Post("/{id}/handled", deps.InboxHandlers.Handled)
					r.Post("/{id}/promote", deps.InboxHandlers.Promote)
					// Hide, unhide or delete a Facebook Page or Instagram comment.
					if deps.InboxHandlers.Hide != nil {
						r.Post("/{id}/hide", deps.InboxHandlers.Hide)
						r.Delete("/{id}", deps.InboxHandlers.Delete)
					}
					if deps.InboxHandlers.PrivateReply != nil {
						r.Post("/{id}/private-reply", deps.InboxHandlers.PrivateReply)
					}
				})
			}

			// Organic publishing: approved videos to connected accounts, the calendar.
			if deps.PublishingHandlers.Schedule != nil {
				r.Route("/publishing", func(r chi.Router) {
					r.Get("/accounts", deps.PublishingHandlers.Accounts)
					if deps.PublishingHandlers.TikTokCreatorInfo != nil {
						r.Get("/accounts/{id}/tiktok-creator-info", deps.PublishingHandlers.TikTokCreatorInfo)
					}
					if deps.PublishingHandlers.YouTubePlaylists != nil {
						r.Get("/accounts/{id}/youtube-playlists", deps.PublishingHandlers.YouTubePlaylists)
					}
					r.Post("/jobs", deps.PublishingHandlers.Schedule)
					if deps.PublishingHandlers.Prepare != nil {
						r.Post("/assets/{assetId}/prepare", deps.PublishingHandlers.Prepare)
					}
					r.Get("/jobs", deps.PublishingHandlers.List)
					r.Post("/jobs/{id}/cancel", deps.PublishingHandlers.Cancel)
					r.Post("/jobs/{id}/retry", deps.PublishingHandlers.Retry)
					r.Post("/jobs/{id}/move", deps.PublishingHandlers.Move)
					if deps.PublishingHandlers.Update != nil {
						r.Patch("/jobs/{id}", deps.PublishingHandlers.Update)
						r.Delete("/jobs/{id}", deps.PublishingHandlers.Delete)
					}
					if deps.PublishingHandlers.PostPlan != nil {
						r.Get("/post-plan", deps.PublishingHandlers.PostPlan)
					}
					if deps.PublishingHandlers.UploadQuote != nil {
						r.Get("/upload-quote", deps.PublishingHandlers.UploadQuote)
					}
					if deps.PublishingHandlers.BestTimes != nil {
						r.Get("/best-times", deps.PublishingHandlers.BestTimes)
						r.Put("/best-times", deps.PublishingHandlers.SaveBestTimes)
					}
					if deps.PublishingHandlers.DeleteFromPlatform != nil {
						r.Post("/jobs/{id}/delete-from-platform", deps.PublishingHandlers.DeleteFromPlatform)
						if deps.PublishingHandlers.SetAudience != nil {
							r.Post("/jobs/{id}/audience", deps.PublishingHandlers.SetAudience)
						}
					}
				})
			}

			// CRM: Proactive suggestions
			if deps.SuggestionHandlers.List != nil {
				r.Get("/suggestions", deps.SuggestionHandlers.List)
				if deps.SuggestionHandlers.Dismiss != nil {
					r.Post("/suggestions/{id}/dismiss", deps.SuggestionHandlers.Dismiss)
				}
			}

			// CRM: Segments
			if deps.SegmentHandlers.Create != nil {
				r.Route("/segments", func(r chi.Router) {
					r.Post("/", deps.SegmentHandlers.Create)
					r.Get("/", deps.SegmentHandlers.List)
					r.Get("/{id}", deps.SegmentHandlers.Get)
					r.Put("/{id}", deps.SegmentHandlers.Update)
					r.Delete("/{id}", deps.SegmentHandlers.Delete)
					r.Post("/{id}/evaluate", deps.SegmentHandlers.Evaluate)
				})
			}

			// Admin routes (platform owner only)
			r.Route("/admin", func(r chi.Router) {
				if deps.RequirePlatformOwner != nil {
					r.Use(deps.RequirePlatformOwner)
				}

				// Provider configuration management
				r.Route("/providers", func(r chi.Router) {
					r.Post("/configure", deps.AdminProviderHandlers.Configure)
					r.Get("/", deps.AdminProviderHandlers.List)
					r.Get("/settings", deps.AdminProviderHandlers.GetSettings)
					// /resolve is the internal service-to-service read path;
					// returns DECRYPTED values so marketflow-ai + worker can
					// bootstrap their clients. Gated by platform-owner/JWT or
					// X-API-Key (same middleware).
					r.Get("/resolve", deps.AdminProviderHandlers.Resolve)
					r.Post("/sync-models", deps.AdminProviderHandlers.SyncModels)
					r.Post("/test", deps.AdminProviderHandlers.Test)
					if deps.AdminProviderHandlers.Defaults != nil {
						r.Get("/defaults", deps.AdminProviderHandlers.Defaults)
						r.Post("/defaults", deps.AdminProviderHandlers.SetDefault)
					}
					if deps.AdminProviderHandlers.Balances != nil {
						r.Get("/balances", deps.AdminProviderHandlers.Balances)
					}
					if deps.AdminProviderHandlers.MediaRoutes != nil {
						r.Get("/media-routes", deps.AdminProviderHandlers.MediaRoutes)
						r.Patch("/media-routes", deps.AdminProviderHandlers.PatchMediaRoutes)
						r.Get("/fal-pricing", deps.AdminProviderHandlers.FalPricing)
					}
					if deps.AdminProviderHandlers.ClipTrials != nil {
						r.Get("/model-prices", deps.AdminProviderHandlers.ModelPrices)
						r.Get("/clip-trials", deps.AdminProviderHandlers.ClipTrials)
						r.Post("/clip-trials", deps.AdminProviderHandlers.StartClipTrial)
					}
					r.Delete("/{id}", deps.AdminProviderHandlers.Deactivate)
				})

				// Platform usage aggregate + audit trail (platform-owner only).
				r.Get("/usage", deps.AnalyticsHandlers.PlatformUsage)
				r.Get("/audit", deps.AnalyticsHandlers.PlatformAudit)

				// Tenant directory (drives /platform/tenants UI + tenant switcher).
				r.Get("/tenants", deps.AdminTenantsHandlers.List)
				// One person across tenants: read-only dry run before any merge (ids and counts only).
				if deps.ContactHandlers.PersonsReport != nil {
					r.Get("/persons/duplicates-report", deps.ContactHandlers.PersonsReport)
				}
				// The merge itself (owner, 10 December 2026): same rule as a new contact, safe to rerun.
				if deps.ContactHandlers.PersonsLink != nil {
					r.Post("/persons/link-unlinked", deps.ContactHandlers.PersonsLink)
				}
				// Identity conflicts (phone of one person, email of another): the owner reviews.
				if deps.ContactHandlers.IdentityConflicts != nil {
					r.Get("/persons/conflicts", deps.ContactHandlers.IdentityConflicts)
					r.Post("/persons/conflicts/{contactID}/resolve", deps.ContactHandlers.IdentityResolve)
				}
				// Seed defaults, fill gaps only (dry run unless dry_run=false).
				if deps.OnboardingHandlers.SeedAll != nil {
					r.Post("/tenants/seed-defaults", deps.OnboardingHandlers.SeedAll)
					r.Post("/tenants/{tenantID}/seed-defaults", deps.OnboardingHandlers.SeedTenant)
				}

				// Monthly provider cost against credits charged, per tenant (Sprint 15).
				if deps.AdminCostReport != nil {
					r.Get("/platform/cost-report", deps.AdminCostReport)
				}
				if deps.AdminFollowUpBacklog != nil {
					r.Post("/leads/follow-up-backlog", deps.AdminFollowUpBacklog)
				}

				// Official Forever product photos for FLP ads, read from the verified sites (plan item 35).
				if deps.AdminFLPOfficialPhotos != nil {
					r.Method(http.MethodPost, "/flp/official-photos/refresh", deps.AdminFLPOfficialPhotos)
				}
				// Brand resource pools: the shared Forever pool and the platform owner's own (resource_pool.go).
				if deps.AdminResourcePools.List != nil {
					r.Get("/resource-pools", deps.AdminResourcePools.List)
					r.Post("/resource-pools/{pool}/items/{id}/file", deps.AdminResourcePools.StoreFile)
				}
				if deps.AdminBrandImagesLinkShared != nil {
					r.Post("/brand-images/link-shared", deps.AdminBrandImagesLinkShared)
				}

				// Service config CRUD (platform defaults + tenant overrides)
				if deps.AdminServiceConfigHandlers.ListPlatform != nil {
					r.Route("/service-config", func(r chi.Router) {
						r.Get("/", deps.AdminServiceConfigHandlers.ListPlatform)
						r.Put("/{key}", deps.AdminServiceConfigHandlers.UpsertPlatform)
						r.Get("/tenant/{tenantId}", deps.AdminServiceConfigHandlers.ListTenant)
						r.Put("/tenant/{tenantId}/{key}", deps.AdminServiceConfigHandlers.UpsertTenant)
						if deps.AdminServiceConfigHandlers.DeleteTenant != nil {
							r.Delete("/tenant/{tenantId}/{key}", deps.AdminServiceConfigHandlers.DeleteTenant)
						}
					})
				}

				// Provider-secret encryption key (view status + rotate).
				// Raw key is never returned. Platform owner only (same gate).
				if deps.AdminEncryptionKeyHandlers.Get != nil {
					r.Route("/encryption-key", func(r chi.Router) {
						r.Get("/", deps.AdminEncryptionKeyHandlers.Get)
						r.Put("/", deps.AdminEncryptionKeyHandlers.Set)
					})
				}
				if deps.EndpointHandlers.List != nil {
					r.Route("/endpoints", func(r chi.Router) {
						r.Get("/", deps.EndpointHandlers.List)
						r.Post("/scan", deps.EndpointHandlers.Scan)
						r.Patch("/{service}", deps.EndpointHandlers.Decide)
					})
				}
			})
		})

		// Internal S2S routes — X-API-Key only, no JWT.
		// Called by platform services (codevertex-website, ordering-backend, etc.)
		// using the shared INTERNAL_SERVICE_KEY to push leads into MarketFlow.
		if deps.InternalServiceKey != "" && deps.InternalLeadHandlers.IngestFromService != nil {
			r.Group(func(r chi.Router) {
				svcKey := deps.InternalServiceKey
				r.Use(func(next http.Handler) http.Handler {
					return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						if !httpware.ValidServiceKey(r, svcKey) {
							Error(w, http.StatusUnauthorized, "unauthorized", "invalid service key", nil)
							return
						}
						next.ServeHTTP(w, r)
					})
				})
				r.Route("/internal", func(r chi.Router) {
					r.Post("/leads", deps.InternalLeadHandlers.IngestFromService)
					if deps.TenantProfileHandlers.WhatsAppNumbersInternal != nil {
						r.Get("/tenants/whatsapp-numbers", deps.TenantProfileHandlers.WhatsAppNumbersInternal)
					}
					if deps.AdsSetupHandlers.InternalLeadReady != nil {
						r.Post("/ads/lead-ready", deps.AdsSetupHandlers.InternalLeadReady)
					}
					if il := deps.InternalLeadHandlers; il.List != nil {
						r.Get("/leads", il.List)
						r.Get("/leads/stats", il.Stats)
						r.Post("/leads/import", il.Import)
						r.Get("/leads/{id}", il.Get)
						r.Patch("/leads/{id}", il.Patch)
						r.Delete("/leads/{id}", il.Delete)
					}
					// Marketing OS context for marketflow-ai (tenant in the query, service key only).
					if deps.MarketingOSHandlers.InternalContext != nil {
						r.Get("/os/context", deps.MarketingOSHandlers.InternalContext)
						if deps.MarketingOSHandlers.BusinessFacts != nil {
							r.Get("/os/business-facts", deps.MarketingOSHandlers.BusinessFacts)
						}
						if deps.MarketingOSHandlers.Results != nil {
							r.Get("/os/results", deps.MarketingOSHandlers.Results)
						}
					}
					if deps.EndpointHandlers.InternalTools != nil {
						r.Get("/endpoints/tools", deps.EndpointHandlers.InternalTools)
					}
					if deps.MarketingOSHandlers.InternalSetupTeam != nil {
						r.Post("/os/team/setup", deps.MarketingOSHandlers.InternalSetupTeam)
					}
					if deps.MarketingOSHandlers.InternalKeepTeamRun != nil {
						r.Post("/os/team/runs", deps.MarketingOSHandlers.InternalKeepTeamRun)
					}
					// Proposal tools and campaign figures for custom agents (Sprint 20 #83).
					if deps.CustomAgentHandlers.InternalCreateProposal != nil {
						r.Post("/agents/proposals", deps.CustomAgentHandlers.InternalCreateProposal)
						r.Get("/agents/campaign-insights", deps.CustomAgentHandlers.InternalCampaignInsights)
					}
					// What the Marketing OS learns from use (Sprint 25): phrasings per intent.
					if deps.LearningHandlers.Phrases != nil {
						r.Get("/learning/phrases", deps.LearningHandlers.Phrases)
						r.Post("/learning/phrases", deps.LearningHandlers.Record)
					}
					// Answers rated helpful, kept as FAQ suggestions for the owner to approve.
					if deps.KnowledgeHandlers.InternalSuggestFAQ != nil {
						r.Post("/knowledge/faq-suggestions", deps.KnowledgeHandlers.InternalSuggestFAQ)
					}
					// marketflow-ai pushes a finished or failed media job (motion poster, video ad).
					if deps.CreativeHandlers.JobCallback != nil {
						r.Post("/creative/jobs/{id}", deps.CreativeHandlers.JobCallback)
					}
					if deps.CreativeHandlers.OSTurnEvent != nil {
						r.Post("/creative/os-turn/events", deps.CreativeHandlers.OSTurnEvent)
					}
					if deps.PublishingHandlers.OSTurnPublish != nil {
						r.Post("/creative/os-turn/publish", deps.PublishingHandlers.OSTurnPublish)
						r.Post("/creative/os-turn/post-plan", deps.PublishingHandlers.OSTurnPostPlan)
					}
					if deps.AdsHandlers.OSTurnBoost != nil {
						r.Post("/ads/os-turn/boost-quote", deps.AdsHandlers.OSTurnBoostQuote)
						r.Post("/ads/os-turn/boost", deps.AdsHandlers.OSTurnBoost)
						r.Post("/ads/os-turn/boost-otp", deps.AdsHandlers.OSTurnBoostOTP)
					}
					if deps.AdsHandlers.OSTurnRun != nil {
						r.Post("/ads/os-turn/run-ads-plan", deps.AdsHandlers.OSTurnRunPlan)
						r.Post("/ads/os-turn/run-ads", deps.AdsHandlers.OSTurnRun)
						r.Post("/ads/os-turn/run-ads-otp", deps.AdsHandlers.OSTurnRunOTP)
					}
					if deps.WhatsAppPoolAsk != nil {
						r.Post("/whatsapp/pool-ask", deps.WhatsAppPoolAsk)
					}
					if deps.ContactHandlers.GetByEmail != nil {
						r.Get("/contacts/by-email", deps.ContactHandlers.GetByEmail)
					}
					if deps.ContactHandlers.GetByPhone != nil {
						r.Get("/contacts/by-phone", deps.ContactHandlers.GetByPhone)
					}
					if deps.ContactHandlers.UpsertByPhone != nil {
						r.Post("/contacts/upsert", deps.ContactHandlers.UpsertByPhone)
					}
					// Batch upsert by email or phone for services moving their contact lists
					// (newsletter signups) into MarketFlow.
					if deps.ContactHandlers.BulkImport != nil {
						r.Post("/contacts/bulk-import", tenantBySlug(deps.ResolveTenantSlug, deps.ContactHandlers.BulkImport))
					}
					if deps.ContactHandlers.SearchInternal != nil {
						r.Get("/contacts/search", deps.ContactHandlers.SearchInternal)
					}
					// Registered before /contacts/{id} so "reach" is never read as a contact id.
					if deps.ContactHandlers.ReachInternal != nil {
						r.Get("/contacts/reach", deps.ContactHandlers.ReachInternal)
					}
					// Also before /contacts/{id}: notifications-api's daily birthday greetings.
					if deps.ContactHandlers.BirthdaysInternal != nil {
						r.Get("/contacts/birthdays", deps.ContactHandlers.BirthdaysInternal)
					}
					if deps.SegmentHandlers.ListInternal != nil {
						r.Get("/segments", deps.SegmentHandlers.ListInternal)
					}
					// Static paths above and /contacts/batch win over /contacts/{id} in chi.
					if deps.ContactHandlers.BatchInternal != nil {
						r.Post("/contacts/batch", deps.ContactHandlers.BatchInternal)
					}
					if deps.ContactHandlers.GetInternal != nil {
						r.Get("/contacts/{id}", deps.ContactHandlers.GetInternal)
					}
					if deps.ContactHandlers.UpdateInternal != nil {
						r.Put("/contacts/{id}", deps.ContactHandlers.UpdateInternal)
					}
					if deps.ContactHandlers.DeleteInternal != nil {
						r.Delete("/contacts/{id}", deps.ContactHandlers.DeleteInternal)
					}
				})
			})
		}

		// OAuth callbacks (public). The provider redirects the browser here without a bearer
		// token, so inside the authenticated group every connect ended in a 401. The HMAC-signed,
		// 10-minute state names the tenant. The paths are registered with Meta, TikTok and Google.
		r.With(readLimit).Get("/integrations/google/callback", deps.IntegrationsHandlers.GoogleCallback)
		r.With(readLimit).Get("/integrations/meta/callback", deps.IntegrationsHandlers.MetaCallback)
		// Meta's required data deletion and deauthorize callbacks (signed_request,
		// verified with the app secret) and the public status of a deletion request.
		if deps.IntegrationsHandlers.MetaDataDeletion != nil {
			r.With(hookLimit).Post("/integrations/meta/data-deletion", deps.IntegrationsHandlers.MetaDataDeletion)
			r.With(hookLimit).Post("/integrations/meta/deauthorize", deps.IntegrationsHandlers.MetaDeauthorize)
			r.With(readLimit).Get("/public/data-deletion/{code}", deps.IntegrationsHandlers.MetaDeletionStatus)
		}
		r.With(readLimit).Get("/integrations/tiktok/callback", deps.IntegrationsHandlers.TikTokCallback)
		if deps.IntegrationsHandlers.TikTokCreatorCallback != nil {
			r.With(readLimit).Get("/integrations/tiktok-creator/callback", deps.IntegrationsHandlers.TikTokCreatorCallback)
			r.With(readLimit).Get("/integrations/tiktok-accounts/callback", deps.IntegrationsHandlers.TikTokBusinessCallback)
		}
		if deps.IntegrationsHandlers.YouTubeCallback != nil {
			r.With(readLimit).Get("/integrations/youtube/callback", deps.IntegrationsHandlers.YouTubeCallback)
		}
		if deps.IntegrationsHandlers.GoogleAdsCallback != nil {
			r.With(readLimit).Get("/integrations/google-ads/callback", deps.IntegrationsHandlers.GoogleAdsCallback)
		}
		if deps.IntegrationsHandlers.SearchConsoleCallback != nil {
			r.With(readLimit).Get("/integrations/search-console/callback", deps.IntegrationsHandlers.SearchConsoleCallback)
		}
		if deps.IntegrationsHandlers.GoogleBusinessCallback != nil {
			r.With(readLimit).Get("/integrations/google-business/callback", deps.IntegrationsHandlers.GoogleBusinessCallback)
		}
		// Google's new-review notifications through the Pub/Sub push subscription (OIDC checked).
		if deps.IntegrationsHandlers.GoogleBusinessPush != nil {
			r.With(hookLimit).Post("/integrations/google-business/pubsub", deps.IntegrationsHandlers.GoogleBusinessPush)
		}

		// Webhook routes (public, no auth — signature-verified by each handler)
		r.Route("/webhooks", func(r chi.Router) {
			r.With(hookLimit).Get("/meta/leadgen", deps.WebhookHandlers.MetaVerify)
			r.With(hookLimit).Post("/meta/leadgen", deps.WebhookHandlers.MetaLeadgen)
			// Internal peer only: a service key, never public (audit MF #6).
			if deps.RequireAuthHandler != nil {
				r.With(deps.RequireAuthHandler, requireServiceCaller).
					Post("/notifications/delivery", deps.WebhookHandlers.NotificationsDelivery)
			}
			r.With(hookLimit).Post("/tiktok/leads", deps.WebhookHandlers.TikTokLeads)
			if deps.PublishingHandlers.TikTokWebhook != nil {
				r.With(hookLimit).Post("/tiktok/events", deps.PublishingHandlers.TikTokWebhook)
			}
		})

		// Public API routes (no auth). Each write has its own per-IP limit (Sprint 7 #61) on top of
		// the global one; the handlers enforce tenant lookup and validation.
		leadLimit := perIP(deps.Limiter, "public-leads", deps.PublicLimits.Leads)
		bookLimit := perIP(deps.Limiter, "public-bookings", deps.PublicLimits.Bookings)
		eventLimit := perIP(deps.Limiter, "public-events", deps.PublicLimits.Events)
		r.Route("/public", func(r chi.Router) {
			r.With(readLimit).Get("/profile/{slug}", deps.PublicHandlers.GetProfile)
			r.With(readLimit).Get("/profile/{slug}/testimonials", deps.PublicHandlers.ListTestimonials)
			if deps.PublicHandlers.SitemapProfiles != nil {
				r.With(readLimit).Get("/sitemap/profiles", deps.PublicHandlers.SitemapProfiles)
			}
			if deps.PublicHandlers.SitemapFunnels != nil {
				r.With(readLimit).Get("/sitemap/funnels", deps.PublicHandlers.SitemapFunnels)
			}
			if deps.SEOHandlers.IndexNowKey != nil {
				r.With(readLimit).Get("/indexnow-key", deps.SEOHandlers.IndexNowKey)
			}
			r.With(readLimit).Get("/funnels/{slug}", deps.PublicHandlers.GetFunnel)
			r.With(leadLimit, deps.TrackLeadCreated).Post("/leads/{slug}", deps.PublicHandlers.CreateLead)
			// A customer's testimonial (multipart, optional photo or video): the booking limit per IP,
			// plus the handler's honeypot, fill time and daily caps.
			if deps.TestimonialHandlers.Submit != nil {
				r.With(bookLimit).Post("/testimonials/{slug}", deps.TestimonialHandlers.Submit)
			}
			r.With(eventLimit).Post("/profile-events", deps.PublicHandlers.RecordProfileEvent)
			r.With(eventLimit).Post("/funnels/{slug}/step-view", deps.PublicHandlers.FunnelStepView)
			if deps.AdsSetupHandlers.GoogleLeadForm != nil {
				r.With(leadLimit).Post("/google-lead-form/{account_id}", deps.AdsSetupHandlers.GoogleLeadForm)
			}
			r.With(readLimit).Get("/availability/{slug}", deps.PublicHandlers.GetAvailability)
			r.With(bookLimit, deps.TrackMeetingBooked).Post("/book/{slug}", deps.PublicHandlers.CreateBooking)
			if deps.PublicHandlers.BookingOptions != nil {
				r.With(readLimit).Get("/book/{slug}/options", deps.PublicHandlers.BookingOptions)
				r.With(readLimit).Get("/book/{slug}/days", deps.PublicHandlers.BookingDays)
			}
			// The heads-up email's "Cancel this post" link (signed, expiring token), limited per
			// IP like the other public writes.
			if deps.CustomAgentHandlers.PublicVetoView != nil {
				r.With(readLimit).Get("/autopilot/veto/{token}", deps.CustomAgentHandlers.PublicVetoView)
				r.With(bookLimit).Post("/autopilot/veto/{token}", deps.CustomAgentHandlers.PublicVetoPost)
			}
			if deps.AdminProviderHandlers.Billing != nil {
				r.With(readLimit).Get("/provider-billing/{provider}", deps.AdminProviderHandlers.Billing)
			}
			// A contact's consent check link (signed, single use, expiring): reading changes
			// nothing, the answer is limited per IP like the other public writes.
			if deps.ConsentReconfirm.PublicView != nil {
				r.With(readLimit).Get("/consent/{token}", deps.ConsentReconfirm.PublicView)
				r.With(bookLimit).Post("/consent/{token}", deps.ConsentReconfirm.PublicAnswer)
			}
			// A customer's Year in Review link (signed, expiring); reading changes nothing.
			if deps.CustomerRecap.PublicView != nil {
				r.With(readLimit).Get("/recap/{token}", deps.CustomerRecap.PublicView)
			}
		})
	})

	// Public short link redirect (no auth required)
	// GET /s/{code} → 302 redirect to target URL
	r.With(readLimit).Get("/s/{code}", deps.ShortLinkHandlers.Redirect)

	// Public funnel hosting — server-rendered HTML landing page (no auth).
	r.With(readLimit).Get("/f/{slug}", deps.PublicHandlers.RenderFunnel)

	// Public FBO profile page (no auth required)
	r.With(readLimit).Get("/p/{slug}", deps.PublicHandlers.GetProfile)

	// Public creative review link (HMAC token, expiring, revocable) → 302 to the draft.
	if deps.CreativeHandlers.OpenReview != nil {
		r.With(readLimit).Get("/r/{token}", deps.CreativeHandlers.OpenReview)
	}

	return r
}

// tenantBySlug lets an internal handler that reads X-Tenant-ID as a UUID also take the tenant's
// slug: a value that is not a UUID is looked up and replaced by the tenant's id.
func tenantBySlug(resolve func(ctx context.Context, slug string) (uuid.UUID, error), next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		v := strings.TrimSpace(r.Header.Get("X-Tenant-ID"))
		if _, err := uuid.Parse(v); err != nil && v != "" && resolve != nil {
			id, err := resolve(r.Context(), strings.ToLower(v))
			if err != nil {
				Error(w, http.StatusBadRequest, "invalid_tenant", "X-Tenant-ID must be a tenant UUID or slug", nil)
				return
			}
			r.Header.Set("X-Tenant-ID", id.String())
		}
		next(w, r)
	}
}
