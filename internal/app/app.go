package app

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	sharedcache "github.com/Bengo-Hub/cache"
	"github.com/Bengo-Hub/httpware/objectstore"
	"github.com/Bengo-Hub/httpware/tenantexport"
	ratelimit "github.com/Bengo-Hub/shared-ratelimit"
	"github.com/google/uuid"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	authclient "github.com/Bengo-Hub/shared-auth-client"
	eventslib "github.com/Bengo-Hub/shared-events"
	"github.com/bengobox/marketflow-api/internal/config"
	"github.com/bengobox/marketflow-api/internal/database"
	"github.com/bengobox/marketflow-api/internal/encryption"
	"github.com/bengobox/marketflow-api/internal/ent"
	enttenant "github.com/bengobox/marketflow-api/internal/ent/tenant"
	"github.com/bengobox/marketflow-api/internal/flp"
	"github.com/bengobox/marketflow-api/internal/httpapi"
	"github.com/bengobox/marketflow-api/internal/httpapi/handlers"
	"github.com/bengobox/marketflow-api/internal/integrations/gbp"
	"github.com/bengobox/marketflow-api/internal/integrations/gcal"
	"github.com/bengobox/marketflow-api/internal/integrations/google"
	"github.com/bengobox/marketflow-api/internal/integrations/meta"
	"github.com/bengobox/marketflow-api/internal/integrations/tiktok"
	mfmiddleware "github.com/bengobox/marketflow-api/internal/middleware"
	"github.com/bengobox/marketflow-api/internal/modules/accounts"
	"github.com/bengobox/marketflow-api/internal/modules/activities"
	"github.com/bengobox/marketflow-api/internal/modules/adcampaigns"
	"github.com/bengobox/marketflow-api/internal/modules/adinterests"
	"github.com/bengobox/marketflow-api/internal/modules/admin"
	"github.com/bengobox/marketflow-api/internal/modules/adsetup"
	"github.com/bengobox/marketflow-api/internal/modules/adsmanager"
	"github.com/bengobox/marketflow-api/internal/modules/analytics"
	"github.com/bengobox/marketflow-api/internal/modules/audit"
	"github.com/bengobox/marketflow-api/internal/modules/autopublish"
	"github.com/bengobox/marketflow-api/internal/modules/brandimages"
	"github.com/bengobox/marketflow-api/internal/modules/campaigns"
	"github.com/bengobox/marketflow-api/internal/modules/consentreconfirm"
	"github.com/bengobox/marketflow-api/internal/modules/contacts"
	"github.com/bengobox/marketflow-api/internal/modules/creative"
	custom_agents "github.com/bengobox/marketflow-api/internal/modules/custom_agents"
	custom_fields "github.com/bengobox/marketflow-api/internal/modules/custom_fields"
	"github.com/bengobox/marketflow-api/internal/modules/customerrecap"
	"github.com/bengobox/marketflow-api/internal/modules/dealpricing"
	"github.com/bengobox/marketflow-api/internal/modules/deals"
	"github.com/bengobox/marketflow-api/internal/modules/endpoints"
	"github.com/bengobox/marketflow-api/internal/modules/funnels"
	"github.com/bengobox/marketflow-api/internal/modules/googleads"
	"github.com/bengobox/marketflow-api/internal/modules/inbox"
	"github.com/bengobox/marketflow-api/internal/modules/integrations"
	"github.com/bengobox/marketflow-api/internal/modules/knowledge"
	"github.com/bengobox/marketflow-api/internal/modules/leads"
	"github.com/bengobox/marketflow-api/internal/modules/learning"
	"github.com/bengobox/marketflow-api/internal/modules/marketingos"
	"github.com/bengobox/marketflow-api/internal/modules/meetings"
	"github.com/bengobox/marketflow-api/internal/modules/onboarding"
	"github.com/bengobox/marketflow-api/internal/modules/pipelines"
	"github.com/bengobox/marketflow-api/internal/modules/presence"
	"github.com/bengobox/marketflow-api/internal/modules/publishing"
	"github.com/bengobox/marketflow-api/internal/modules/rbac"
	"github.com/bengobox/marketflow-api/internal/modules/segments"
	"github.com/bengobox/marketflow-api/internal/modules/seo"
	"github.com/bengobox/marketflow-api/internal/modules/sequences"
	"github.com/bengobox/marketflow-api/internal/modules/shortlinks"
	"github.com/bengobox/marketflow-api/internal/modules/tasks"
	"github.com/bengobox/marketflow-api/internal/modules/tenant"
	"github.com/bengobox/marketflow-api/internal/modules/testimonials"
	"github.com/bengobox/marketflow-api/internal/modules/todayprompts"
	"github.com/bengobox/marketflow-api/internal/modules/videoshare"
	"github.com/bengobox/marketflow-api/internal/modules/webhooks"
	"github.com/bengobox/marketflow-api/internal/modules/whatsapppool"
	"github.com/bengobox/marketflow-api/internal/notifications"
	"github.com/bengobox/marketflow-api/internal/platform/outletview"
	"github.com/bengobox/marketflow-api/internal/platform/actionlink"
	"github.com/bengobox/marketflow-api/internal/platform/adbudget"
	"github.com/bengobox/marketflow-api/internal/platform/adtier"
	"github.com/bengobox/marketflow-api/internal/platform/compliance"
	platformevents "github.com/bengobox/marketflow-api/internal/platform/events"
	"github.com/bengobox/marketflow-api/internal/platform/fieldsuggest"
	"github.com/bengobox/marketflow-api/internal/platform/fxrate"
	"github.com/bengobox/marketflow-api/internal/platform/library"
	"github.com/bengobox/marketflow-api/internal/platform/planroom"
	"github.com/bengobox/marketflow-api/internal/platform/publicweb"
	"github.com/bengobox/marketflow-api/internal/platform/shareddefaults"
	"github.com/bengobox/marketflow-api/internal/platform/subscriptions"
	"github.com/bengobox/marketflow-api/internal/providers"
	"github.com/bengobox/marketflow-api/internal/worker"
	"github.com/nats-io/nats.go"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"
)

// App wires core dependencies and exposes server lifecycle controls.
type App struct {
	cfg                  *config.Config
	logger               *zap.Logger
	entClient            *ent.Client
	db                   *sql.DB
	redis                *redis.Client
	natsConn             *nats.Conn
	outboxPublisher      *eventslib.OutboxPoller
	tenantConsumer       *platformevents.TenantConsumer
	subscriptionConsumer *platformevents.SubscriptionConsumer
	providerManager      *providers.Manager
	rbacService          *rbac.Service
	usagePublisher       *mfmiddleware.UsagePublisher
	httpServer           *http.Server
}

// New constructs the application.
// tenantExportHandler serves auth-api's SSO tenant backups (httpware/tenantexport). Nil without an
// INTERNAL_SERVICE_KEY, so the export is never reachable unauthenticated.
// whatsAppRichConfig reads the WhatsApp window and media limits; a bad value keeps its default.
func whatsAppRichConfig(logger *zap.Logger) creative.WhatsAppConfig {
	cfg, err := creative.WhatsAppConfigFromEnv(os.Getenv)
	if err != nil {
		logger.Warn("whatsapp rich sends: using the defaults", zap.Error(err))
	}
	return cfg
}

// whatsAppTemplateConfig reads the utility template names for outside the window (MF_WA_TPL_*).
func whatsAppTemplateConfig(logger *zap.Logger) creative.WhatsAppTemplateConfig {
	cfg, err := creative.WhatsAppTemplateConfigFromEnv(os.Getenv)
	if err != nil {
		logger.Warn("whatsapp templates: using the defaults", zap.Error(err))
	}
	return cfg
}

func tenantExportHandler(db *sql.DB, internalKey string) http.Handler {
	if internalKey == "" {
		return nil
	}
	return tenantexport.Handler(db, tenantexport.Options{Service: "marketflow", InternalKey: internalKey})
}

func New(ctx context.Context, cfg *config.Config, logger *zap.Logger) (*App, error) {
	if v := strings.TrimSpace(os.Getenv("MF_DEFAULT_PRIVACY_URL")); strings.HasPrefix(v, "https://") {
		creative.DefaultPrivacyURL = v
	}
	// ── Database ──────────────────────────────────────────────────────────
	entClient, sqlDB, err := database.NewClient(ctx, cfg.Database)
	if err != nil {
		return nil, err
	}
	outletview.Register(entClient)
	// Schema migrations run once per rollout in marketflow-migrate (entrypoint, advisory-locked,
	// direct DSN). The in-app copy (POSTGRES_RUN_MIGRATIONS, default true) is gone: any pod
	// started without that variable would have migrated unlocked from every replica.

	// ── Redis ─────────────────────────────────────────────────────────────
	redisClient, err := sharedcache.NewRedis(ctx, sharedcache.RedisConfig{
		Addr: cfg.Redis.Addr, Password: cfg.Redis.Password, DB: cfg.Redis.DB, TLS: cfg.Redis.EnableTLS,
	})
	if err != nil {
		return nil, err
	}
	// Scheduled work runs once per period fleet-wide (sharedcache.ClaimPeriod).
	sharedcache.SetLeaseClient(redisClient)

	// ── NATS Event Publishing (optional) ──────────────────────────────────
	var natsConn *nats.Conn
	var outboxPub *eventslib.OutboxPoller
	if cfg.Events.Enabled {
		natsConn, err = platformevents.Connect(cfg.Events, logger.Named("nats"))
		if err != nil {
			return nil, fmt.Errorf("connect to NATS: %w", err)
		}
		logger.Info("NATS connection established", zap.String("url", cfg.Events.NATSURL))
		// Drop revoked/rotated API keys from every validator on this pod at once.
		_ = eventslib.NewBroadcaster(logger, natsConn, "auth").Subscribe("apikey.changed", func(m eventslib.BroadcastMessage) {
			authclient.InvalidateAPIKeyHash(string(m.Data))
		})

		outboxRepo := eventslib.NewSQLOutboxRepository(sqlDB)
		js, err := natsConn.JetStream()
		if err != nil {
			return nil, fmt.Errorf("jetstream for the outbox: %w", err)
		}
		// JetStream confirms it stored the event. Core NATS only buffers it in this pod, and the poller
		// deletes the row either way, so an outage could lose lead.created.
		out := eventslib.NewJetStreamAdapter(js, logger)
		outboxPub = eventslib.NewOutboxPoller(outboxRepo, out, logger, eventslib.PollerConfig{
			BatchSize:  cfg.Events.OutboxBatchSize,
			PollPeriod: cfg.Events.OutboxPollPeriod,
			OnParked:   eventslib.ParkedAlert("marketflow", out, logger),
		})
		outboxPub.Start(ctx)
	}

	// ── Provider-secret Encryption Key Provider ───────────────────────────
	// DB-first (platform ServiceConfig encryption_key), env fallback
	// (MF_SECURITY_ENCRYPTION_KEY). Empty candidate list ⇒ encryption disabled.
	keyProvider := encryption.NewKeyProvider(entClient, cfg.Security.EncryptionKey)

	// ── Provider Config Manager ───────────────────────────────────────────
	providerMgr := providers.NewManager(entClient, keyProvider, cfg.App.Environment, cfg.Security.PlatformTenant, logger)

	// ── Tenant Syncer ─────────────────────────────────────────────────────
	tenantSyncer := tenant.NewSyncer(entClient, logger)
	// The shared settings businesses inherit, kept in step with the platform rows.
	shareddefaults.Watch(context.Background(), entClient, time.Minute, logger)
	// Backfill the default Walk-in customer for all existing tenants (idempotent, one-shot at boot).
	go func() {
		bgCtx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		tenantSyncer.EnsureWalkInForAllTenants(bgCtx)
	}()
	// One-off fixup: normalised dedup keys on older contacts and linked owner contacts in the
	// platform CRM, so bookings recognise existing customers. One replica, once (idempotent).
	go func() {
		bgCtx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		defer cancel()
		tenantSyncer.BackfillContactKeys(bgCtx, sharedcache.ClaimOnce)
	}()
	// One-off fixup: connected YouTube, TikTok, Facebook and Instagram accounts fill each
	// tenant's empty public profile links. One replica, once (idempotent).
	go func() {
		bgCtx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		integrations.BackfillProfileLinks(bgCtx, entClient, sharedcache.ClaimOnce, logger)
	}()

	// ── RBAC ──────────────────────────────────────────────────────────────
	rbacRepo := rbac.NewEntRepository(entClient)
	rbacService := rbac.NewService(rbacRepo, logger)

	// ── Subscriptions S2S client (consumer entitlement gating) ─────────────
	// Used by NATS event consumers (tenant_id, no JWT) to gate OPTIONAL feature-
	// specific CRM projections. consumerFeatureGate mirrors the HTTP-layer gating
	// contract; cached per tenant; fails open on subscriptions-api outage. Core
	// customer/contact/tenant identity sync (which MarketFlow owns) is never gated.
	// The demo tenant follows the free plan wherever the cached snapshot is read (owner, 2026-12-02).
	subscriptions.SetDemoPlan(cfg.Security.DemoPlanCode)
	subscriptions.SetLogger(logger.Named("subscriptions"))
	subsClient := subscriptions.NewClient(subscriptions.Config{
		ServiceURL: cfg.Subscriptions.URL,
		APIKey:     cfg.Subscriptions.APIKey,
	})
	consumerFeatureGate := func(ctx context.Context, tenantID, feature string) bool {
		return subsClient.ConsumerHasFeature(ctx, tenantID, feature)
	}

	// ── NATS Tenant Consumer ──────────────────────────────────────────────
	var tenantConsumer *platformevents.TenantConsumer
	var subscriptionConsumer *platformevents.SubscriptionConsumer
	if natsConn != nil {
		tenantConsumer = platformevents.NewTenantConsumer(natsConn, tenantSyncer, logger)
		if err := tenantConsumer.Start(); err != nil {
			logger.Warn("failed to start tenant consumer", zap.Error(err))
		}

		subCacheSub := subscriptions.NewCacheSubscriber(redisClient, logger)
		if err := subCacheSub.Start(natsConn); err != nil {
			logger.Warn("app: failed to start subscription cache subscriber", zap.Error(err))
		}

		loyaltyConsumer := platformevents.NewLoyaltyConsumer(entClient, logger)
		loyaltyConsumer.SetFeatureGate(consumerFeatureGate)
		if err := loyaltyConsumer.Start(natsConn); err != nil {
			logger.Warn("app: failed to start loyalty tier consumer", zap.Error(err))
		}

		subscriptionConsumer = platformevents.NewSubscriptionConsumer(natsConn, entClient, logger)
		if err := subscriptionConsumer.Start(); err != nil {
			logger.Warn("app: failed to start subscription consumer", zap.Error(err))
		}
		// Opt-outs and the deletion of a business are handled by the worker (worker/unsubscribe.go,
		// worker/tenant_purge.go): neither may be lost while a pod restarts.
	}

	// ── Platform Provider Admin Handler ────────────────────────────────────
	platformProviderHandler := admin.NewPlatformProviderHandler(entClient, keyProvider, logger).
		WithBalances(redisClient, cfg.AI.ProviderBalancesKey).
		WithAI(cfg.CrossService.AIURL, cfg.CrossService.InternalServiceKey).
		// Automatic media route upgrades on Sync models go through the model watch's alert path
		// (auth-api's Slack channel and email to the platform admins).
		WithAlerts(worker.NewPlatformAlert(entClient,
			notifications.New(notifications.Config{BaseURL: cfg.CrossService.NotificationsURL, APIKey: cfg.CrossService.InternalServiceKey}),
			cfg.Security.AuthServiceURL, cfg.CrossService.InternalServiceKey, cfg.Security.PlatformTenant, logger))
	encryptionKeyHandler := admin.NewEncryptionKeyHandler(entClient, keyProvider, logger)
	endpointStore := endpoints.EntStore{DB: entClient}
	scanServices, err := endpoints.ServicesFromConfig(cfg.EndpointScan.Services)
	if err != nil {
		return nil, err
	}
	endpointHandler := &endpoints.Handler{Store: endpointStore, Logger: logger,
		Scanner: endpoints.NewScanner(endpointStore, scanServices, cfg.EndpointScan.Key(cfg.CrossService.InternalServiceKey), logger)}
	adminTenantsHandler := admin.NewTenantsHandler(entClient, logger)
	// The platform default currency a tenant gets with no choice and no mapped SSO country.
	tenant.PlatformCurrency = cfg.Money.DefaultCurrency
	// MarketFlow's own pages are never a business's privacy policy.
	tenant.PlatformTenantSlug = cfg.Security.PlatformTenant
	for _, raw := range []string{cfg.CrossService.PortalURL, cfg.Security.AuthServiceURL, cfg.Autopilot.TermsPageURL} {
		if u, err := url.Parse(raw); err == nil && u.Hostname() != "" {
			tenant.PlatformHosts = append(tenant.PlatformHosts, u.Hostname())
		}
	}
	// One exchange-rate helper for the whole API: treasury's platform rates over S2S in the shared
	// Redis cache (MF_MONEY_FX_CACHE_TTL), the last treasury rate while it is down
	// (MF_MONEY_FX_STALE_FOR), and the configured default for reports only.
	fxRates := fxrate.New(cfg.CrossService.TreasuryURL, cfg.CrossService.InternalServiceKey, cfg.Security.PlatformTenant,
		sharedcache.New(redisClient, logger)).
		WithCachePolicy(cfg.Money.FXCacheTTL, cfg.Money.FXStaleFor).
		WithDefaults(fxrate.ParseDefaults(cfg.Money.FXDefaultKESPer))
	// The cost report prices USD costs with that rate (treasury, else its last rate, else the
	// configured default).
	costReportHandler := admin.NewCostReportHandler(entClient, sqlDB, fxRates.KESPerOrDefault, logger).
		// The platform owner's own spend (no credits) is shown apart.
		WithPlatformSlug(cfg.Security.PlatformTenant).
		// The AI use section: measured AI cost (marketflow-ai's cost ledger in subscriptions-api),
		// the fixed outputs' unit margins and each plan's worst case (owner, 2026-12-04).
		WithAIUsage(subsClient, func(ctx context.Context, p subscriptions.PlanSnapshot) float64 {
			return marketingos.PlatformFreeBudgetKES(ctx, entClient, &p)
		})
	serviceConfigHandler := admin.NewServiceConfigHandler(entClient, logger)

	// ── Auth Middleware (JWT via shared auth-client JWKS) ──────────────────
	var authMiddleware *authclient.AuthMiddleware
	if cfg.Security.RequireJWT {
		authConfig := authclient.DefaultConfig(
			cfg.Security.JWKSUrl,
			cfg.Security.JWTIssuer,
			cfg.Security.JWTAudience,
		)
		authConfig.RedisClient = redisClient
		validator, err := authclient.NewValidator(authConfig)
		if err != nil {
			return nil, fmt.Errorf("create JWT validator: %w", err)
		}
		// Accept platform X-API-Key in addition to JWT so service-to-service
		// callers (marketflow-ai agent tools, notifications-api, marketflow-worker)
		// can reach tenant-scoped endpoints without a user token.
		apiKeyValidator := authclient.NewAPIKeyValidator(cfg.Security.AuthServiceURL, nil)
		authMiddleware = authclient.NewAuthMiddlewareWithAPIKey(validator, apiKeyValidator)
		logger.Info("auth middleware initialized (JWT + platform X-API-Key)",
			zap.String("jwks_url", cfg.Security.JWKSUrl),
			zap.String("issuer", cfg.Security.JWTIssuer),
		)
	} else {
		logger.Warn("JWT auth disabled — all routes are unprotected (development mode only)")
	}

	// ── Module Services ───────────────────────────────────────────────────
	// Plan limits: the numbers are subscriptions-api's, the counts MarketFlow's own rows. Leads and
	// contacts from forms, ads, bookings and syncs are never lost past a limit: they are kept,
	// flagged, and the owner is emailed once a billing period (owner, 2026-12-02).
	planCounters := planroom.Counters(entClient, subsClient.PeriodStart)
	planCounters[integrations.LimitKey] = func(ctx context.Context, tid uuid.UUID) (int, error) {
		return integrations.CountConnected(ctx, entClient, tid)
	}
	planOverage := &planroom.Overage{
		DB: entClient, Limit: subsClient.StrictLimit, PeriodStart: subsClient.PeriodStart, Count: planCounters,
		Claim:  sharedcache.ClaimOnce,
		Notif:  notifications.New(notifications.Config{BaseURL: cfg.CrossService.NotificationsURL, APIKey: cfg.CrossService.InternalServiceKey}),
		Logger: logger.Named("plan_limits"),
	}

	leadService := leads.NewService(entClient, logger).WithLeadLimit(planroom.LeadLimit{O: planOverage})
	leadHandler := leads.NewHandler(leadService, logger)

	identitySender := creative.NewPlatformWhatsApp(entClient,
		notifications.New(notifications.Config{BaseURL: cfg.CrossService.NotificationsURL, APIKey: cfg.CrossService.InternalServiceKey}),
		cfg.Security.PlatformTenant, "marketflow-api")
	contactService := contacts.NewService(entClient, logger).WithContactLimit(planroom.ContactLimit{O: planOverage}).
		// Persons phase 2: a code to the new email or phone confirms a change to the shared person.
		WithIdentityCodes(&contacts.IdentityCodes{
			Store:        contacts.RedisCodeStore{RDB: redisClient},
			SendWhatsApp: identitySender.SendOTP,
			SendEmail:    identitySender.SendEmailOTP,
		})
	segmentService := segments.NewService(entClient, logger)
	// Customers' Year in Review (plan 2026-12-24): composed from pos-api and ordering-backend by
	// CRM contact id and opened by a signed link; a recap send's reach narrows to the customers
	// with a year and adds each one's link.
	recapLinks := customerrecap.NewLinks(encryption.KeyFromEnv(cfg.Security.EncryptionKey))
	customerRecaps := &customerrecap.Service{DB: entClient, Cache: sharedcache.New(redisClient, logger),
		Sources: []customerrecap.Source{
			{Name: "pos", BaseURL: cfg.CrossService.POSURL},
			{Name: "ordering", BaseURL: cfg.CrossService.OrderingURL},
		},
		ServiceKey: cfg.CrossService.InternalServiceKey, Links: recapLinks,
		PortalURL: cfg.CrossService.PortalURL, Log: logger.Named("customer-recap")}
	customerRecapHandler := &customerrecap.Handler{Svc: customerRecaps}
	contactHandler := contacts.NewHandler(contactService, logger,
		contacts.WithSegmentFilter(segmentService.MemberPredicates),
		contacts.WithReachDecorator(customerRecaps.ReachDecorator()),
		contacts.WithView360Config(contacts.View360Config{
			OrderingURL: cfg.CrossService.OrderingURL,
			POSURL:      cfg.CrossService.POSURL,
			TreasuryURL: cfg.CrossService.TreasuryURL,
			ServiceKey:  cfg.CrossService.InternalServiceKey,
		}),
	)

	shortLinkService := shortlinks.NewService(entClient, logger, "")
	shortLinkHandler := shortlinks.NewHandler(shortLinkService, logger)

	kbService := knowledge.NewService(entClient, logger)
	kbHandler := knowledge.NewHandler(kbService, logger)

	campaignService := campaigns.NewService(entClient, logger).WithBroadcaster(notifications.New(notifications.Config{BaseURL: cfg.CrossService.NotificationsURL, APIKey: cfg.CrossService.InternalServiceKey})).
		WithRecapLinks(recapLinks != nil).WithRecapWhatsApp(cfg.CrossService.RecapWhatsAppTemplate)
	// Paid campaigns are checked against each platform's lowest daily budget (adbudget).
	campaignHandler := campaigns.NewHandler(campaignService, logger).WithBudgetCheck(func(ctx context.Context, tid uuid.UUID, in adbudget.Input) adbudget.Result {
		if in.Floors == nil {
			in.Floors = adbudget.Floors(ctx, entClient, tid)
		}
		return adbudget.Check(ctx, in, adbudget.MinimumsUSD(ctx, entClient, tid), adbudget.RateFromKESPer(fxRates.KESPer))
	})

	funnelService := funnels.NewService(entClient, logger)
	funnelHandler := funnels.NewHandler(funnelService, logger)
	funnelAnalyticsHandler := funnels.NewAnalyticsHandler(funnelService, redisClient, entClient, logger)

	sequenceService := sequences.NewService(entClient, logger)
	sequenceHandler := sequences.NewHandler(sequenceService, logger)

	meetingService := meetings.NewService(entClient, gcal.NewSyncer(entClient, keyProvider, logger), logger)
	// OWASP M2: daily caps on invites sent to outside addresses (public booking page and the AI's
	// book_meeting tool), shared by both entry points.
	bookingGuard := meetings.NewBookingGuard(ratelimit.NewQuota(redisClient), meetings.BookingCaps{
		PerTenantDay: cfg.Security.BookingsPerTenantDay,
		PerEmailDay:  cfg.Security.BookingsPerEmailDay,
		PerIPDay:     cfg.Security.BookingsPerIPDay,
	}, logger)
	meetingHandler := meetings.NewHandler(meetingService, logger).WithBookingGuard(bookingGuard)
	// A visitor the assistant books is qualified, as on the booking page; a lead already past
	// contacted (qualified, won, lost) keeps its status.
	meetingHandler.WithLeadQualifier(leadService.QualifyIfOpen)
	// A lead deleted for good takes its meetings' Google Calendar events with it.
	leadService.WithMeetingRemover(meetingService.Delete)
	availabilitySvc := gcal.NewAvailabilityService(entClient, keyProvider, logger)

	analyticsHandler := analytics.NewHandler(entClient, logger).WithCache(sharedcache.New(redisClient, logger))
	auditHandler := audit.NewHandler(entClient, logger)

	// CRM Sprint 9 modules
	dealService := deals.NewService(entClient, logger).WithOnWon(leadService.DealWon)
	dealHandler := deals.NewHandler(dealService, logger)

	pipelineService := pipelines.NewService(entClient, logger)
	pipelineHandler := pipelines.NewHandler(pipelineService, logger)

	accountService := accounts.NewService(entClient, logger)
	accountHandler := accounts.NewHandler(accountService, logger)

	activityService := activities.NewService(entClient, logger)
	activityHandler := activities.NewHandler(activityService, logger)

	taskService := tasks.NewService(entClient, logger)
	taskHandler := tasks.NewHandler(taskService, logger)

	customFieldService := custom_fields.NewService(entClient, logger)
	customFieldHandler := custom_fields.NewHandler(customFieldService, logger)

	// Ad autopilot veto window (Sprint 20, owner 2026-11-14): the plan feature is read strictly
	// (fail closed, never the demo bypass), together with the tenant's acceptance of the terms.
	custom_agents.SetDefaultVeto(cfg.Autopilot.DefaultVetoHours)
	strictFeature := func(ctx context.Context, tenantID, feature string) bool {
		return subsClient.StrictHasFeature(ctx, tenantID, feature)
	}
	// The pipeline is built further down with the Studio; an agent switched off, set back to
	// approve-each or deleted has its waiting veto-window posts cancelled through it at once.
	var autopilotPipeline *autopublish.Pipeline
	// The Autopilot terms are auth-api's versioned legal document (owner 2026-11-14): one cached
	// client for the settings page and the pipeline. A typed nil must not become a non-nil interface.
	var autopilotTerms custom_agents.TermsSource
	if c := cfg.Autopilot.TermsSource(cfg.Security.AuthServiceURL, cfg.CrossService.InternalServiceKey); c != nil {
		autopilotTerms = c
	}
	customAgentServiceOpts := []func(*custom_agents.Service){custom_agents.WithPlatformTenant(cfg.Security.PlatformTenant),
		custom_agents.WithCreditForecaster(custom_agents.NewCreditForecaster(cfg.CrossService.AIURL, cfg.CrossService.InternalServiceKey)),
		custom_agents.WithAutoPublishGate(strictFeature, cfg.Autopilot.TermsVersion),
		custom_agents.WithTermsEffectiveAt(cfg.Autopilot.TermsEffective()),
		custom_agents.WithTermsSource(autopilotTerms, cfg.Autopilot.TermsPageURL),
		custom_agents.WithFeatureCheck(subsClient.StrictFeature),
		// Autopilot agents (owner 2026-11-14): marketflow_autopilot and max_autopilot_agents, read
		// strictly; the platform tenant is exempt.
		custom_agents.WithAutopilotPlan(subsClient.StrictFeature, subsClient.StrictLimit),
		custom_agents.WithAgentChanged(func(ctx context.Context, tenantID, agentID uuid.UUID) {
			if autopilotPipeline != nil {
				autopilotPipeline.AgentChanged(ctx, tenantID, agentID)
			}
		})}
	if natsConn != nil {
		customAgentServiceOpts = append(customAgentServiceOpts, custom_agents.WithNATS(natsConn))
	}
	customAgentService := custom_agents.NewService(entClient, logger, customAgentServiceOpts...)
	customAgentHandler := custom_agents.NewHandler(customAgentService, logger)
	// Changing, switching or deleting an Autopilot agent is an admin's (owner 2026-11-25).
	customAgentHandler.CanAdmin = func(ctx context.Context, tenantID uuid.UUID) bool {
		return rbacService.CallerHasAnyRole(ctx, tenantID, rbac.RoleTenantAdmin)
	}
	// Choosing the veto window and accepting its terms is for the roles that approve ads.
	customAgentHandler.CanApprove = func(ctx context.Context, tenantID uuid.UUID) bool {
		return rbacService.CallerHasAnyRole(ctx, tenantID, creative.ApprovalRoles...)
	}
	// What an approved agent proposal runs (Sprint 20 #83): the Studio's own brief and script
	// steps, with their quota, plan and credit checks, and a campaign pause that leaves a campaign
	// on an ad platform to its boost. Render, post and launch are finished on their own screens.
	// No AI credits, no paid Studio work (owner, 2026-12-03): every Studio service reads the balance
	// from marketflow-ai before it queues a render, a script or a storyboard.
	creditBalance := creative.AICreditBalance(cfg.CrossService.AIURL, cfg.CrossService.InternalServiceKey)
	// One gate reads everything before it goes out in a business's name (owner, 2026-12-26): ads,
	// captions, boosts, bulk messages, sequences and lead pages. Only the roles that approve ads may
	// go ahead with a doubt, with their reason in the audit log.
	complianceGate := compliance.New(entClient, cfg.CrossService.AIURL, cfg.CrossService.InternalServiceKey,
		sharedcache.New(redisClient, logger), creative.RestrictedCategories, logger)
	if complianceGate != nil {
		complianceGate.MayOverride = func(ctx context.Context, tenantID uuid.UUID) bool {
			return rbacService.CallerHasAnyRole(ctx, tenantID, creative.ApprovalRoles...)
		}
	}
	campaignHandler.Compliance, funnelHandler.Compliance, sequenceHandler.Compliance = complianceGate, complianceGate, complianceGate
	proposalStudio := creative.NewService(entClient, logger).WithQuota(ratelimit.NewQuota(redisClient)).WithFeatureCheck(consumerFeatureGate).WithCreditBalance(creditBalance)
	customAgentService.SetProposalActions(custom_agents.ProposalActions{
		Brief: func(ctx context.Context, tenantID uuid.UUID, by *uuid.UUID, args map[string]any) (uuid.UUID, error) {
			b, err := proposalStudio.CreateBrief(ctx, tenantID, by, custom_agents.BriefInputOf(args))
			if err != nil {
				return uuid.Nil, err
			}
			return b.ID, nil
		},
		Script: func(ctx context.Context, tenantID, briefID uuid.UUID, videoKind string) (uuid.UUID, error) {
			v, err := proposalStudio.CreateVideoAd(ctx, tenantID, briefID, proposalStudio.WithVideoDefaults(ctx, tenantID, briefID, creative.VideoAdInput{Kind: videoKind}))
			if err != nil {
				return uuid.Nil, err
			}
			return v.ID, nil
		},
		Pause: func(ctx context.Context, tenantID, campaignID uuid.UUID) error {
			_, err := campaignService.Pause(ctx, tenantID, campaignID)
			if errors.Is(err, campaigns.ErrPlatformManaged) {
				return custom_agents.ErrHandOff
			}
			return err
		},
	})
	crawlerReader := marketingos.NewCrawlerReader(cfg.CrossService.CrawlerURL, cfg.CrossService.InternalServiceKey)
	marketingOSService := marketingos.NewService(entClient, subsClient, logger).
		// Team setup reads the website and online store from auth-api, their owner, read only.
		WithWebPresence(func(ctx context.Context, tenantID uuid.UUID) (bool, bool) {
			t, err := entClient.Tenant.Get(ctx, tenantID)
			if err != nil || tenantSyncer == nil {
				return false, false
			}
			p, err := tenantSyncer.AuthProfile(ctx, t.Slug)
			if err != nil || p == nil {
				return false, false
			}
			return strings.TrimSpace(p.Website) != "" || strings.TrimSpace(p.Storefront) != "", true
		}).
		// The chat's business facts read the account record from auth-api (cached 10 minutes).
		WithAccountFacts(func(ctx context.Context, slug string) (marketingos.AccountFacts, error) {
			if tenantSyncer == nil {
				return marketingos.AccountFacts{}, fmt.Errorf("auth-api is not configured")
			}
			p, err := tenantSyncer.AuthProfile(ctx, slug)
			if err != nil || p == nil {
				return marketingos.AccountFacts{}, fmt.Errorf("account facts: %w", err)
			}
			return marketingos.AccountFacts{Name: p.Name, Phone: p.ContactPhone, Email: p.ContactEmail, Website: p.Website, Storefront: p.Storefront,
				Address: p.Address, City: p.City}, nil
		}).
		// The public link falls to the newest published lead page (action-link resolver, Phase 4).
		WithFunnelLink(func(ctx context.Context, t *ent.Tenant, portal string) string {
			return actionlink.NewestFunnel(ctx, entClient, t, portal)
		}).
		// Sites that add their address and hours in the browser are read through the crawler.
		WithPageReader(crawlerReader).
		// The chat sends visitors to the business's own page and booking page.
		WithPortal(cfg.CrossService.PortalURL).
		// Its delivery areas and fees come from logistics-api, their owner, read live.
		WithDeliveryAreas(marketingos.NewAreaReader(cfg.CrossService.LogisticsURL)).
		WithPrivacy(creative.TenantPrivacyURL).
		// Only the platform owner's tenant gets every plan level in the AI work (not demo tenants).
		WithPlatformTenant(cfg.Security.PlatformTenant).
		// A demo tenant follows the free plan's features and chat limit (its password is public).
		WithDemoPlan(cfg.Security.DemoPlanCode)
	marketingOSHandler := marketingos.NewHandler(marketingOSService, logger)
	marketingOSHandler.Complaints = marketingos.NewComplaintFinder(cfg.CrossService.AIURL, cfg.CrossService.InternalServiceKey)
	marketingOSHandler.ScanQuota = marketingos.NewScanQuotaReader(cfg.CrossService.AIURL, cfg.CrossService.InternalServiceKey)
	learningHandler := learning.NewHandler(learning.NewStore(entClient), logger)
	marketingOSHandler.CanManage = func(ctx context.Context, tenantID uuid.UUID) bool {
		return rbacService.CallerHasAnyRole(ctx, tenantID, creative.ApprovalRoles...)
	}
	// One cached reader of codevertex-website's catalogue and courses serves both the
	// onboarding draft and the platform tenant's offering picker.
	websiteCatalog := onboarding.NewWebsiteCatalog(cfg.CrossService.WebsiteURL, sharedcache.New(redisClient, logger)).
		WithPublicURL(cfg.CrossService.WebsitePublicURL)
	// Every tenant's own offers (public profile and brand context) are included, so a business
	// without inventory or ordering still has something to advertise (owner, 2026-11-28).
	catalogueOfferings := dealpricing.Offerings(entClient, dealpricing.Options{
		InventoryURL: cfg.CrossService.InventoryURL, POSURL: cfg.CrossService.POSURL,
		InternalKey: cfg.CrossService.InternalServiceKey, PlatformTenant: cfg.Security.PlatformTenant,
		Website: websiteCatalog, Brand: marketingOSService,
	}, logger)
	// Deal amounts link to what the tenant already prices (owner, 2026-11-29): the same offering
	// picker, and for the platform tenant subscriptions-api's plans and credit bundles, converted
	// to the deal's currency with the one treasury rate helper. A lead's new deal is prefilled
	// from the line it asked about. The worker's deal repair wires the same sources.
	dealpricing.Wire(dealService, entClient, catalogueOfferings, subsClient, cfg.Security.PlatformTenant, fxRates.ConvertForDisplay)
	leadService.WithDealPricing(dealService)
	// Team setup also sees what the business sells in its own systems, not only the knowledge
	// base: inventory, POS promotions and, for the platform tenant, the website catalogue.
	marketingOSService.WithCatalogue(func(ctx context.Context, tenantID uuid.UUID) bool {
		list, err := catalogueOfferings.Search(ctx, tenantID, "", 1)
		return err == nil && len(list) > 0
	})
	// Onboarding: setup checklist and a brand context draft from the business's own data
	// (account details, best sellers, website catalogue for the platform tenant).
	// Brand images (WP3, owner 2026-11-12): private objects under the tenant's prefix, the same
	// shared object storage configuration as the worker (OBJECT_STORAGE_*).
	brandImagesCfg, err := brandimages.ConfigFromEnv(os.Getenv)
	if err != nil {
		logger.Warn("brand image limits: using the defaults", zap.Error(err))
	}
	mediaStore, err := objectstore.New("marketflow", objectstore.FromEnv())
	if err != nil {
		logger.Warn("object storage unavailable; brand image uploads off", zap.Error(err))
	}
	// Kept-file limits by plan and the platform's daily storage cap (owner, 2026-12-01, plan M3).
	adsGate := adtier.FromClient(subsClient)
	if adsGate != nil {
		adsGate.Exempt = adtier.ExemptTenants(entClient, cfg.Security.PlatformTenant)
	}
	libraryGuard := &library.Guard{DB: entClient, Ents: library.EntsOf(subsClient), Incr: library.RedisIncr(redisClient),
		BrandImages: brandimages.Usage}
	brandImagesSvc := brandimages.NewService(entClient, mediaStore, brandImagesCfg, logger).
		WithFaceEnded(creative.NewPurger(entClient, mediaStore, logger).EndFace).WithGuard(libraryGuard).
		// Shared files (pool, official Forever photos, featured products, stock) are linked, never
		// copied per business (owner, 2026-12-04).
		WithShared(creative.SharedFiles(entClient, cfg.CrossService.PortalURL)).
		WithInherited(creative.InheritedPictures(entClient, cfg.CrossService.PortalURL))
	// Website pictures first (owner, 2026-11-14): a business that already shows itself on its own
	// site (auth-api website and storefront) gets those pictures linked; it uploads only the rest.
	if tenantSyncer != nil {
		brandImagesSvc.WithSiteImport(func(ctx context.Context, tenantID uuid.UUID) ([]string, error) {
			t, err := entClient.Tenant.Get(ctx, tenantID)
			if err != nil {
				return nil, err
			}
			var cands []string
			if p, perr := tenantSyncer.AuthProfile(ctx, t.Slug); perr == nil && p != nil {
				cands = append(cands, p.Website, p.Storefront)
			}
			// Then the website on the MarketFlow profile; a Forever business's website is its /p
			// page (owner, 2026-12-02), so it always has one.
			if socials, ok := t.Metadata["socials"].(map[string]any); ok {
				w, _ := socials["website"].(string)
				cands = append(cands, w)
			}
			if t.BusinessType == tenant.BusinessTypeFLP {
				cands = append(cands, (&flp.LinkBuilder{TenantSlug: t.Slug}).ProfileURL())
			}
			var sites []string
			seen := map[string]bool{}
			for _, s := range cands {
				if s = strings.TrimSpace(s); s != "" && !seen[s] {
					seen[s] = true
					sites = append(sites, s)
				}
			}
			return sites, nil
		})
		go func() {
			ticker := time.NewTicker(time.Hour)
			defer ticker.Stop()
			for {
				if sharedcache.ClaimPeriod(ctx, "marketflow:brand-images-site", brandImagesCfg.SiteSweepEvery) {
					brandImagesSvc.SweepSiteImports(ctx, brandImagesCfg.SiteRetryAfter, brandImagesCfg.SiteSweepLimit)
				}
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
				}
			}
		}()
	}
	// "Made for you today" (plan item 55): the day's video and poster ideas per business, cached in
	// Redis for the day and written again when the brand context or research changes. Paying plans
	// are written ahead once a day (ClaimOnce per business and day, fleet-wide).
	todayPrompts := todayprompts.New(entClient, redisClient, subsClient,
		creative.NewTopOfferings(catalogueOfferings, cfg.CrossService.POSURL, cfg.CrossService.InternalServiceKey, logger),
		cfg.CrossService.AIURL, cfg.CrossService.InternalServiceKey, cfg.Security.PlatformTenant, logger).
		WithLanguage(marketingos.AdLanguageFor)
	marketingOSService.WithChangeHook(todayPrompts.Invalidate)
	go todayPrompts.RunDaily(ctx)
	todayPromptsHandler := todayprompts.NewHandler(todayPrompts, logger)
	brandImagesHandler := brandimages.NewHandler(brandImagesSvc, logger)
	brandLinks := brandimages.NewLinker(mediaStore, brandImagesCfg.RenderLinkTTL)
	onboardingHandler := onboarding.NewHandler(onboarding.NewService(entClient, marketingOSService, tenantSyncer,
		creative.NewTopOfferings(catalogueOfferings, cfg.CrossService.POSURL, cfg.CrossService.InternalServiceKey, logger),
		websiteCatalog, cfg.Security.PlatformTenant, logger).WithBrandImagesMin(brandImagesCfg.Min).WithPlanStatus(subsClient.PlanStatus).
		// Shared pictures a business inherits (Forever: featured, pool, official) count for the step.
		WithInheritedPictures(func(ctx context.Context, t *ent.Tenant) int { return len(brandImagesSvc.Inherited(ctx, t)) }).
		// Seed defaults (platform owner): marketingos stays the only brand context writer, and the
		// knowledge base keeps drafted answers as pending suggestions.
		WithSeed(onboarding.SeedDeps{
			SaveBrand:     marketingOSService.SaveBrandContext,
			Facts:         marketingOSService.BusinessFacts,
			KBTitles:      kbService.TenantTitles,
			DraftFAQ:      kbService.DraftFAQ,
			TeamSetupDone: marketingOSService.TeamSetupDone,
			SetupTeam:     marketingOSService.SetupTeamIfNew,
			SyncAccount:   tenantSyncer.Refresh,
		}), logger)
	// Ad autopilot veto window: a job report settled here carries the agent's video on at once
	// (the worker's sweep catches anything missed). It works through its own Studio service with
	// the daily render quota, and quotes renders through marketflow-ai like the Studio.
	// The worker posts landscape ads to vertical platforms as a 9:16 copy made by marketflow-ai.
	canReframe := cfg.CrossService.AIURL != ""
	// The worker posts a poster outside Instagram's shapes as its 4:5 fit copy (photo_fit.go).
	canFitPhoto := mediaStore != nil && mediaStore.Enabled()
	pubStore := &publishing.EntStore{DB: entClient, Keys: keyProvider, CanReframe: canReframe, CanFitPhoto: canFitPhoto}
	autopilotPipeline = autopublish.New(autopublish.Deps{DB: entClient,
		Studio: creative.NewService(entClient, logger).WithQuota(ratelimit.NewQuota(redisClient)).WithFeatureCheck(consumerFeatureGate).WithCreditBalance(creditBalance).WithFiles(creativeFiles(mediaStore)).WithLinkedPictures(brandImagesSvc).
			WithBrandImagesMin(brandImagesCfg.Min).WithCompliance(complianceGate),
		Quoter: creative.NewRenderer(entClient, cfg.CrossService.AIURL, cfg.CrossService.InternalServiceKey, logger).WithBrandImages(brandLinks).
			WithFacts(marketingOSService.BusinessFacts, crawlerReader),
		Publish: pubStore,
		Gate:    custom_agents.AutoPublishGate{DB: entClient, PlatformSlug: cfg.Security.PlatformTenant, HasFeature: strictFeature, TermsVersion: cfg.Autopilot.TermsVersion, TermsEffectiveAt: cfg.Autopilot.TermsEffective(), CheckFeature: subsClient.StrictFeature, Terms: autopilotTerms, TermsPageURL: cfg.Autopilot.TermsPageURL},
		Notif:   notifications.New(notifications.Config{BaseURL: cfg.CrossService.NotificationsURL, APIKey: cfg.CrossService.InternalServiceKey}),
		Links:   autopublish.NewVetoLinks(encryption.KeyFromEnv(cfg.Security.EncryptionKey)),
		AppURL:  cfg.CrossService.PortalURL, Config: cfg.Autopilot, Logger: logger})
	// Review links are signed with the env encryption key (stable, like the OAuth
	// state), separated from it by the token's own HMAC domain.
	// One kit prepares every post and ad (owner 2026-11-25): the ad's lead page, its links, the
	// caption and the contacts, for the Studio, WhatsApp, Run ads, Boost and the autopilot.
	postKit := &creative.PostKit{Svc: creative.NewService(entClient, logger).WithLeadFunnels(funnelService.ForAds()),
		Search: catalogueOfferings.Search,
		Jobs: creative.NewRenderer(entClient, cfg.CrossService.AIURL, cfg.CrossService.InternalServiceKey, logger).
			WithFacts(marketingOSService.BusinessFacts, crawlerReader),
		Base: cfg.CrossService.PortalURL}
	autopilotPipeline.Kit = postKit
	// Each platform's post carries its own short link and CTA line (owner, 2026-11-29).
	pubStore.PlatformCaption = postKit.PlatformCaption
	// Device uploads used as generation inputs are recycled over the plan's level (input_recycle.go).
	inputRecycler := creative.NewInputRecycler(entClient, libraryGuard, brandImagesSvc, creativeFiles(mediaStore), logger)
	creativeHandler := creative.NewHandler(creative.NewService(entClient, logger).WithQuota(ratelimit.NewQuota(redisClient)).
		WithInputRecycler(inputRecycler).WithCompliance(complianceGate).
		// A version deleted permanently loses its stored files at once (delete_version.go).
		WithFiles(creativeFiles(mediaStore)).
		// Approvals keep files within the plan; Google-made pictures join the Studio on plans that share them (M2, M3).
		WithLibrary(libraryGuard).WithCrossShare(func(ctx context.Context, tid uuid.UUID) bool { return adsGate.Has(ctx, tid, adtier.CrossShare) }).
		// An owner's own video goes straight to the bucket (upload.go).
		WithUploads(mediaStore).
		WithLeadFunnels(funnelService.ForAds()).WithBrandImagesMin(brandImagesCfg.Min).
		// Ticked Facebook, Instagram and stock pictures are kept as copies when an ad uses them (asset_keep.go).
		WithLinkedPictures(brandImagesSvc).
		// Gate G0: a video is made only when the plan includes that kind of video (plan_gate.go).
		// Pictures made with AI and the Studio tools (remix, tactics, teaser series) are new plan
		// features, allowed until the catalogue lists them.
		WithFeatureCheck(creative.NewFeatureGate(consumerFeatureGate, subsClient.FeatureInCatalog)).WithCreditBalance(creditBalance).
		// Remix (a number a month), tactics and the teaser series by plan (studio_gate.go).
		WithStudioGate(&creative.StudioGate{Limit: subsClient.StrictLimit,
			PeriodStart: subsClient.PeriodStart, Exempt: adtier.ExemptTenants(entClient, cfg.Security.PlatformTenant)}),
		creative.NewReviews(entClient, encryption.KeyFromEnv(cfg.Security.EncryptionKey)),
		catalogueOfferings, logger).
		WithApprover(func(ctx context.Context, tenantID uuid.UUID) bool {
			return rbacService.CallerHasAnyRole(ctx, tenantID, creative.ApprovalRoles...)
		}).
		// marketflow-ai's job callback settles motion posters and video ads here;
		// the worker's renderer starts them and polls only when a push is overdue.
		// The API's renderer still needs marketflow-ai's URL and key for the Studio's direct calls
		// (video quote, storyboard, ad templates): an empty URL made each of those fail with
		// "unsupported protocol scheme" (fixed 2026-11-19). Run is never started here, so this
		// instance does not poll the queue.
		WithJobs(creative.NewRenderer(entClient, cfg.CrossService.AIURL, cfg.CrossService.InternalServiceKey, logger).WithBrandImages(brandLinks).
			WithInputRecycler(inputRecycler).
			// The address, contacts and website pages for the setting brief and the end card (place.go).
			WithFacts(marketingOSService.BusinessFacts, crawlerReader).WithCardLink(postKit).
			// A video made from a WhatsApp turn: marketflow-ai writes the storyboard and finished-ad
			// messages (with the render code); they go out from the platform number.
			WithOSTurn(creative.NewWhatsAppTurnNotifier(cfg.CrossService.AIURL, cfg.CrossService.InternalServiceKey,
				creative.NewPlatformWhatsApp(entClient,
					notifications.New(notifications.Config{BaseURL: cfg.CrossService.NotificationsURL, APIKey: cfg.CrossService.InternalServiceKey}),
					cfg.Security.PlatformTenant, "marketflow-api").
					// The storyboard link, the finished ad as a video and the render buttons, while
					// the requester's 24-hour window is open (the worker marks it on each message).
					WithRich(redisClient, whatsAppRichConfig(logger)).
					// Outside the window: the approved mf_video_ready template, or nothing.
					WithTemplates(whatsAppTemplateConfig(logger), logger), logger)).
			WithAutopilot(autopilotPipeline)).
		WithPostKit(postKit)
	// Boost, post and reply are also open to the Meta App Review account (owner 2026-11-12); the
	// role gate keeps it to exactly those routes. Approving an ad stays with the approving roles.
	reviewActionRoles := rbac.WithAppReviewer(creative.ApprovalRoles)
	// Paid ads (Sprint 18): off until the platform ads/meta_enabled switch; the approving roles
	// launch and pause; launch credits go through marketflow-ai's charge route.
	adsHandler := &adsmanager.Handler{DB: entClient, Keys: keyProvider,
		Meta: meta.NewClient("").WithSecret(meta.PlatformSecret(entClient, keyProvider, cfg.Meta.AppSecret)),
		// Ads start near the business's town: its head office (auth-api outlets), else its profile.
		BusinessCity:    marketingOSService.BusinessTown,
		BusinessAddress: marketingOSService.HeadOfficeAddress,
		// Strict: paid_ads_launch waives the launch charge, so an outage must not grant it.
		HasFeature: func(ctx context.Context, tenantID, feature string) bool {
			return subsClient.StrictHasFeature(ctx, tenantID, feature)
		},
		// Dynamic creative grants no money: the platform owner's bypass applies.
		PlanFeature:   consumerFeatureGate,
		Charge:        adsmanager.AICharge(cfg.CrossService.AIURL, cfg.CrossService.InternalServiceKey),
		LaunchCredits: adsmanager.DefaultLaunchCredits, Enabled: adsmanager.MetaEnabled(entClient), Logger: logger.Named("ads"),
		WABoost: adsmanager.WABoostDefaults{BudgetKES: cfg.Meta.WABoostBudgetKES, Days: cfg.Meta.WABoostDays, Objective: cfg.Meta.WABoostObjective},
		CanLaunch: func(ctx context.Context, tenantID uuid.UUID) bool {
			return rbacService.CallerHasAnyRole(ctx, tenantID, reviewActionRoles...)
		},
		// Audit M1: a boost at or above the tenant's threshold needs a WhatsApp code sent to the
		// launcher's verified number from the platform number.
		Codes: &adsmanager.BoostCodes{
			Store: adsmanager.RedisOTPStore{RDB: redisClient},
			Send: creative.NewPlatformWhatsApp(entClient,
				notifications.New(notifications.Config{BaseURL: cfg.CrossService.NotificationsURL, APIKey: cfg.CrossService.InternalServiceKey}),
				cfg.Security.PlatformTenant, "marketflow-api").SendOTP,
			Phone: adsmanager.VerifiedPhone(redisClient, cfg.Security.AuthServiceURL, cfg.CrossService.InternalServiceKey),
		},
		// A non-KES boost is sized in KES with treasury's platform rate (shared cache, or its last
		// rate); never the configured default. No rate means the code is required.
		KESPer:      fxRates.KESPer,
		AdLink:      postKit.AdLink,
		PrivacyURL:  creative.TenantPrivacyURL,
		AdText:      postKit.AdText,
		BookingLink: postKit.BookingLink,
		// A boost with no headline gets one from the field writer (meta_ad_headline).
		Writer:     &fieldsuggest.Client{URL: cfg.CrossService.AIURL, Key: cfg.CrossService.InternalServiceKey},
		Compliance: complianceGate, AdFacts: postKit.Svc.AdFacts,
	}
	// The interests a Meta ad's audience starts from, for the dialog and the optimiser alike.
	adsHandler.Interests = &adinterests.Finder{DB: entClient, Meta: adsHandler.Meta, Writer: adsHandler.Writer, Logger: logger.Named("ads-interests")}
	// Run ads (item 64): one plan for Meta, Google Ads and TikTok after a video is approved. Meta
	// runs through the boost above; Google Ads is created with the platform Google Ads client;
	// TikTok is guided until run_ads.tiktok_mode is api (Marketing API approved).
	adsHandler.RunAds = &adsmanager.RunAdsDeps{
		GoogleTokens: google.NewTokensFor(entClient, keyProvider, google.ProviderGoogleAds, google.ProviderGoogleAdsName),
		GoogleExtra: func(ctx context.Context) (map[string]string, error) {
			_, extra, err := google.LoadClient(ctx, entClient, keyProvider, google.ProviderGoogleAds, google.ProviderGoogleAdsName)
			return extra, err
		},
		GoogleHTTP:  &http.Client{Timeout: 60 * time.Second},
		BrandImages: brandLinks.Links,
		Fetch:       publicweb.Client(30*time.Second, 3),
		Currency: func(ctx context.Context, tenantID uuid.UUID) string {
			return tenant.CurrencyOf(ctx, entClient, tenantID, tenant.PlatformCurrency)
		},
		PublicPage: func(slug string) string {
			base := strings.TrimSuffix(cfg.CrossService.PortalURL, "/")
			if base == "" || slug == "" {
				return ""
			}
			return base + "/p/" + url.PathEscape(slug)
		},
		// TikTok through the Marketing API, used only while run_ads.tiktok_mode is "api" (set it
		// once TikTok approves the app; no restart needed). Uploads get a longer timeout.
		TikTok: &adsmanager.TikTokAPI{Client: tiktok.NewClientTimeout(5 * time.Minute), Keys: keyProvider,
			Download: publicweb.Client(5*time.Minute, 3)},
	}
	// Google Ads (owner 2026-11-19): the business's own account results and conversion mapping;
	// an admin changes the mapping (the role gate too).
	googleAdsHandler := googleads.New(entClient, keyProvider, logger.Named("google-ads"))
	// The unified Campaigns list over every connected Google Ads, Meta and TikTok ad account, read
	// live and cached (service config ads.campaigns_cache, 30 minutes), owner 2026-11-29.
	// Budget, total limit and end date of a running campaign (plan section O): raises wait for an
	// approving user, who also gets them on WhatsApp in their window.
	budgetNotices := &adcampaigns.Notifier{DB: entClient, RDB: redisClient, AppURL: cfg.CrossService.PortalURL, Logger: logger.Named("budget-notice"),
		WA: creative.NewPlatformWhatsApp(entClient,
			notifications.New(notifications.Config{BaseURL: cfg.CrossService.NotificationsURL, APIKey: cfg.CrossService.InternalServiceKey}),
			cfg.Security.PlatformTenant, "marketflow-api").WithRich(redisClient, whatsAppRichConfig(logger)).
			WithTemplates(whatsAppTemplateConfig(logger), logger)}
	adCampaignsSvc := adcampaigns.New(entClient, keyProvider,
		meta.NewClient("").WithSecret(meta.PlatformSecret(entClient, keyProvider, cfg.Meta.AppSecret)), tiktok.NewClient(),
		sharedcache.New(redisClient, logger), logger).WithWebsite(func(ctx context.Context, slug string) string {
		if p, err := tenantSyncer.AuthProfile(ctx, slug); err == nil && p != nil {
			return p.Website
		}
		return ""
	}).WithBudget(adcampaigns.BudgetDeps{KESPer: fxRates.KESPer, Notify: budgetNotices.Pending,
		Currency: func(ctx context.Context, tenantID uuid.UUID) string {
			return tenant.CurrencyOf(ctx, entClient, tenantID, tenant.PlatformCurrency)
		}})
	adCampaignsHandler := adcampaigns.NewHandler(adCampaignsSvc, logger)
	googleAdsHandler.CanManage = func(ctx context.Context, tenantID uuid.UUID) bool {
		return rbacService.CallerHasAnyRole(ctx, tenantID, rbac.RoleTenantAdmin)
	}
	// Ads account setup assistant (item 65): the fixes are for the approving roles only.
	adsSetupHandler := &adsetup.Handler{DB: entClient, Keys: keyProvider,
		Tokens: google.NewTokensFor(entClient, keyProvider, google.ProviderGoogleAds, google.ProviderGoogleAdsName),
		HTTP:   &http.Client{Timeout: 30 * time.Second},
		Meta:   meta.NewClient("").WithSecret(meta.PlatformSecret(entClient, keyProvider, cfg.Meta.AppSecret)),
		TikTok: tiktok.NewClient(), Web: publicweb.Client(8*time.Second, 3),
		Links: brandLinks.Links, Fetch: publicweb.Client(30*time.Second, 3),
		Inherited: creative.InheritedPictures(entClient, cfg.CrossService.PortalURL),
		Facts:     marketingOSService.BusinessFacts, Logger: logger.Named("ads-setup"),
		CanManage: func(ctx context.Context, tenantID uuid.UUID) bool {
			return rbacService.CallerHasAnyRole(ctx, tenantID, creative.ApprovalRoles...)
		},
		// A budget raise is held at the Run ads cap, read in the ad account's currency (plan N).
		Currency: func(ctx context.Context, tenantID uuid.UUID) string {
			return tenant.CurrencyOf(ctx, entClient, tenantID, tenant.PlatformCurrency)
		},
		KESPer: fxRates.KESPer,
		// Google's budget raises pass the budget card's whole-campaign cap rule (owner, 2026-12-01).
		RaiseCheck: adcampaigns.RaiseCheckFor(adCampaignsSvc),
		Lock:       adsetup.RedisLock(redisClient),
	}
	// The auto-optimiser (owner, 2026-11-30): free fixes with Undo, approvals for anything else.
	adsSetupHandler.Auto = adsetup.NewAutoOptimiser(adsSetupHandler, cfg.CrossService.AIURL, cfg.CrossService.InternalServiceKey, cfg.CrossService.PortalURL)
	adsSetupHandler.Auto.PanelCopy = creative.NewRenderer(entClient, cfg.CrossService.AIURL, cfg.CrossService.InternalServiceKey, logger).
		WithBrandImages(brandLinks).WithFacts(marketingOSService.BusinessFacts, crawlerReader).WithCardLink(postKit).PanelCopy
	adsSetupHandler.CreateLead = adsetup.LeadCreator(leadService)
	// Ad optimisations by plan and Google-made pictures into Brand images (plan M2, M3).
	adsSetupHandler.Gate, adsSetupHandler.Images, adsSetupHandler.Interests = adsGate, brandImagesSvc, adsHandler.Interests
	// Campaign budget changes are approved, dismissed and undone on the optimiser's routes too.
	adsSetupHandler.Budget = func(ctx context.Context, tenantID, id uuid.UUID, action, by string) (any, error) {
		return adCampaignsHandler.Service().BudgetAction(ctx, tenantID, id, action, by)
	}
	adsSetupHandler.BudgetFail = func(w http.ResponseWriter, err error) { adcampaigns.BudgetFail(w, logger, err) }
	adsHandler.Gate = adsSetupHandler.Gate
	// Social inbox (Sprint 22): the approving roles may reply for the business.
	inboxHandler := inbox.NewHandler(entClient, keyProvider, leadService, inbox.NewGraph(meta.GraphURL).WithProof(meta.PlatformSecret(entClient, keyProvider, cfg.Meta.AppSecret)), logger)
	inboxHandler.CanReply = func(ctx context.Context, tenantID uuid.UUID) bool {
		return rbacService.CallerHasAnyRole(ctx, tenantID, reviewActionRoles...)
	}
	// Hiding or deleting a comment on the business's own post: members and above, plus the reviewer.
	inboxHandler.CanModerate = func(ctx context.Context, tenantID uuid.UUID) bool {
		return rbacService.CallerHasAnyRole(ctx, tenantID, reviewActionRoles...)
	}
	// Owner 2026-11-10: approved videos are removed 48 hours after they are posted or downloaded;
	// the admins are emailed the link first.
	afterUse := &creative.AfterUse{DB: entClient, Logger: logger, Notify: creative.EmailAfterUse(entClient,
		notifications.New(notifications.Config{BaseURL: cfg.CrossService.NotificationsURL, APIKey: cfg.CrossService.InternalServiceKey}),
		cfg.CrossService.PortalURL, logger),
		// An owner's upload is deleted as soon as its posts are out (owner, 2026-12-05).
		Files: creativeFiles(mediaStore)}
	creativeHandler.AfterUse = afterUse
	autopilotPipeline.AfterUse = afterUse
	// The Studio's picture picker (owner 2026-12-03: no owner pastes photo links): the offering's
	// photos, its own page, the website and the stored brand pictures, gathered for the owner.
	listLinks := brandimages.NewLinker(mediaStore, brandImagesCfg.ListLinkTTL)
	// The worker's autopilot builds the same picker from the same sources (creative.NewPicker).
	creativeHandler.Assets = creative.NewPicker(creative.PickerSources{DB: entClient, Pictures: brandImagesSvc, Links: listLinks.Links,
		Cache: sharedcache.New(redisClient, logger), Offerings: catalogueOfferings,
		// The business's own recent Facebook Page and Instagram pictures, read with the tokens it
		// already connected (plan item 35); read-only Graph calls.
		Social: meta.NewClient("").WithSecret(meta.PlatformSecret(entClient, keyProvider, cfg.Meta.AppSecret)), SocialKeys: keyProvider,
		Logger: logger}).
		// "Make pictures with AI" (plan item 35): marketflow-ai makes them, Brand images keeps them.
		WithAIPictures(creative.NewAIPictureMaker(entClient, brandImagesSvc, marketingOSService.GetBrandContext,
			cfg.CrossService.AIURL, cfg.CrossService.InternalServiceKey, logger).
			// Free stock photos (Pexels first, then Unsplash) before any picture is made with AI;
			// a provider whose key is not set is skipped.
			WithStock(creative.NewStockSearcher(cfg.Stock.PexelsKey, cfg.Stock.UnsplashKey, cfg.Stock.UnsplashApp,
				sharedcache.New(redisClient, logger), logger).
				// Keys saved in the platform's Providers page win over the env keys (stock_keys.go).
				WithSavedKeys(creative.SavedStockKeys(entClient, keyProvider))))
	// Video ads made without the picker (WhatsApp, agent proposals) start from the picker's own choice.
	creativeHandler.UsePickerForUnpickedAds(proposalStudio)
	// Consent check (owner 2026-12-01): contacts whose opt-in has no recorded source are asked once
	// to confirm it; the API previews, starts and records answers, the worker sends.
	consentHandler := &consentreconfirm.Handler{
		Svc: &consentreconfirm.Service{DB: entClient, Links: consentreconfirm.NewLinks(encryption.KeyFromEnv(cfg.Security.EncryptionKey)),
			AppURL: cfg.CrossService.PortalURL, Logger: logger.Named("consent-reconfirm")},
		CanStart: func(r *http.Request, tenantID uuid.UUID) bool {
			return rbacService.CallerHasAnyRole(r.Context(), tenantID, rbac.RoleTenantAdmin)
		},
	}
	// Video sharing between businesses (owner 2026-12-01): request and consent on both sides,
	// linked not copied; the creative.video_sharing setting decides who may share with whom.
	videoShares := &videoshare.Service{DB: entClient, Logger: logger.Named("videoshare"), AppURL: cfg.CrossService.PortalURL,
		Notify: notifications.New(notifications.Config{BaseURL: cfg.CrossService.NotificationsURL, APIKey: cfg.CrossService.InternalServiceKey}),
		HasFeature: func(ctx context.Context, tenantID uuid.UUID, code string) bool {
			return subsClient.ConsumerHasFeature(ctx, tenantID.String(), code)
		}}
	videoShareHandler := &videoshare.Handler{Svc: videoShares, Logger: logger.Named("videoshare.handler"),
		CanManage: func(ctx context.Context, tenantID uuid.UUID) bool {
			return rbacService.CallerHasAnyRole(ctx, tenantID, rbac.RoleTenantAdmin)
		}}
	// Deleting an ad for good ends its shares, with a notice to both businesses.
	creativeHandler.EndShares = videoShares.EndForVersions
	// The agents' posts in their veto window, the signed-in veto (the approving roles) and the
	// emailed cancel link.
	autopublishHandler := autopublish.NewHandler(autopilotPipeline, logger)
	autopublishHandler.CanApprove = func(ctx context.Context, tenantID uuid.UUID) bool {
		return rbacService.CallerHasAnyRole(ctx, tenantID, creative.ApprovalRoles...)
	}
	// Organic publishing: the same roles that approve an ad may post it or cancel a post.
	publishingHandler := publishing.NewHandler(&publishing.EntStore{DB: entClient, Keys: keyProvider, CanReframe: canReframe,
		CanFitPhoto: canFitPhoto, PlatformCaption: postKit.PlatformCaption}, logger)
	publishingHandler.CanPost = func(ctx context.Context, tenantID uuid.UUID) bool {
		return rbacService.CallerHasAnyRole(ctx, tenantID, reviewActionRoles...)
	}
	publishingHandler.OnJobDone = afterUse.CheckJob
	publishingHandler.OnAssetCheck = afterUse.Check
	// Post now is now (owner 2026-12-02): the 9:16 copy a vertical platform needs starts when the
	// publish dialog opens, through the worker's own reframer.
	if canReframe {
		publishingHandler.Reframer = &publishing.EntReframer{DB: entClient, AIURL: cfg.CrossService.AIURL, ServiceKey: cfg.CrossService.InternalServiceKey}
	}
	// Posting an owner's own upload costs AI credits per platform on a plan without it (owner,
	// 2026-12-05; publishing.upload_post), spent through marketflow-ai's charge route.
	publishingHandler.HasFeature = consumerFeatureGate
	publishingHandler.UploadCharge = &publishing.UploadCharge{DB: entClient, HasFeature: consumerFeatureGate, InCatalog: subsClient.FeatureInCatalog,
		Balance: creditBalance, Logger: logger.Named("publishing.upload_charge")}
	if strings.TrimSpace(cfg.CrossService.AIURL) != "" {
		publishingHandler.UploadCharge.Charge = adsmanager.AICharge(cfg.CrossService.AIURL, cfg.CrossService.InternalServiceKey)
	}
	publishingHandler.LeadPage = postKit.LeadPageOf
	publishingHandler.Caption = func(ctx context.Context, tenantID, versionID uuid.UUID) (string, error) {
		p, err := postKit.Preset(ctx, tenantID, versionID)
		return p.Caption, err
	}
	publishingHandler.Preset = func(ctx context.Context, tenantID, versionID uuid.UUID) (publishing.PlanPreset, error) {
		p, err := postKit.Preset(ctx, tenantID, versionID)
		out := publishing.PlanPreset{Caption: p.Caption, Hashtags: p.Hashtags, PlaylistName: p.PlaylistName}
		if s := p.Series; s != nil {
			if at, perr := time.Parse(time.RFC3339, s.PublishAt); perr == nil {
				out.SeriesAt = &at
			}
			out.SeriesLabel = fmt.Sprintf("Teaser %d of %d", s.Index, s.Total)
		}
		return out, err
	}
	// Approve and post from WhatsApp (Sprint 17): marketflow-ai redeems the code, this route does
	// the Studio's approve and organic post with the same checks; never paid ads.
	waApprover := creative.NewService(entClient, logger).WithFiles(creativeFiles(mediaStore)).WithLibrary(libraryGuard).WithCompliance(complianceGate)
	publishingHandler.CheckCaption = waApprover.CheckCaption
	publishingHandler.WhatsApp = publishing.WhatsAppPublishDeps{
		Check: waApprover.CheckApproval,
		IsApprover: func(ctx context.Context, tenantID, authUserID uuid.UUID) bool {
			return rbac.AuthUserHasAnyRole(ctx, entClient, tenantID, authUserID, creative.ApprovalRoles)
		},
		NeedsReview: creative.FlaggedForReview,
		Approve: func(ctx context.Context, tenantID, versionID, by uuid.UUID) error {
			_, err := waApprover.ApproveFromWhatsApp(ctx, tenantID, versionID, by)
			if errors.Is(err, creative.ErrPPBApprovalRequired) {
				return fmt.Errorf("%w: %w", publishing.ErrPPBHold, err)
			}
			return err
		},
	}
	// Delete from platform: admins (owner 2026-11-25) plus the app reviewer, who must show
	// instagram_manage_contents in App Review; members cannot. Only where the platform's API
	// allows it (TikTok has no delete, so it is left out and answers with its manual steps).
	deleteRoles := rbac.WithAppReviewer([]string{rbac.RoleTenantAdmin})
	publishingHandler.CanDelete = func(ctx context.Context, tenantID uuid.UUID) bool {
		return rbacService.CallerHasAnyRole(ctx, tenantID, deleteRoles...)
	}
	{
		pubSecret := meta.PlatformSecret(entClient, keyProvider, cfg.Meta.AppSecret)
		deleters := []publishing.Deleter{
			publishing.NewFacebookReels(meta.GraphURL).WithProof(pubSecret),
			publishing.NewInstagramReels(meta.GraphURL).WithProof(pubSecret),
			publishing.NewYouTubeShorts(publishing.YouTubeUploadBase, publishing.YouTubeAPIBase, ""),
		}
		publishingHandler.Deleters = make(map[string]publishing.Deleter, len(deleters))
		for _, d := range deleters {
			publishingHandler.Deleters[d.Platform()] = d
		}
	}

	segmentHandler := segments.NewHandler(segmentService, logger)

	// ── Subscription usage + plan gate ────────────────────────────────
	usagePub := mfmiddleware.NewUsagePublisher(cfg.Subscriptions.URL, cfg.Subscriptions.APIKey, logger)
	// Creates follow the tenant's plan, read from subscriptions-api (the platform owner's exempt
	// snapshot carries every feature and no limits).
	planGate := &mfmiddleware.PlanGate{
		HasFeature: subsClient.ConsumerHasFeature,
		Limit:      subsClient.StrictLimit,
		Count:      planCounters,
		Logger:     logger.Named("plan_gate"),
	}
	// A new integration needs room under max_integrations; reconnecting one the tenant has passes.
	planIntegration := func(route string) func(http.Handler) http.Handler {
		provider := integrations.AuthorizeProviders[route]
		return planGate.RoomUnless(integrations.LimitKey, func(ctx context.Context, tid uuid.UUID) bool {
			return integrations.IsConnected(ctx, entClient, tid, provider)
		})
	}

	// Integrations OAuth flow handler. Uses the env encryption key as the HMAC
	// key for signing `state`; no separate secret needed. This is the OAuth
	// state-signing key (must stay stable across the redirect round-trip) and is
	// deliberately kept on the env value rather than the rotatable DB key.
	integrationsHandler := integrations.NewHandler(entClient, encryption.KeyFromEnv(cfg.Security.EncryptionKey), keyProvider, logger).
		WithPortal(cfg.CrossService.PortalURL).
		WithMeta(cfg.Meta.AppSecret, cfg.Meta.DeletionStatusURL).
		// Google Business Profile (owner 2026-12-20): MarketFlow owns the connection. The review
		// link goes to auth-api's tenant record, where ordering and notifications read it.
		WithGoogleBusiness(integrations.GoogleBusinessDeps{
			ReviewLink: gbp.SSOLink{AuthURL: cfg.Security.AuthServiceURL, Key: cfg.CrossService.InternalServiceKey},
			Push:       &gbp.PushVerifier{}}).
		// OWASP M1: connect states are single use and bound to the starting browser.
		WithStateStore(redisClient, cfg.Redis.Namespace, cfg.Security.OAuthBrowserBinding).
		// A chained connect (TikTok in one go) checks max_integrations for each step it starts.
		WithStepRoom(func(ctx context.Context, tid uuid.UUID, provider string) bool {
			return planGate.HasRoom(ctx, tid, integrations.LimitKey, func(ctx context.Context, tid uuid.UUID) bool {
				return integrations.IsConnected(ctx, entClient, tid, provider)
			})
		}).
		// "Set my Page website" (owner, 2026-11-30): the approving roles only.
		WithPageWebsite(integrations.PageWebsiteDeps{
			Graph: meta.NewClient("").WithSecret(meta.PlatformSecret(entClient, keyProvider, cfg.Meta.AppSecret)),
			// The business's website, else storefront, else its /p/ page when it is a Forever tenant.
			Link: marketingOSService.PublicLink,
			CanManage: func(ctx context.Context, tenantID uuid.UUID) bool {
				return rbacService.CallerHasAnyRole(ctx, tenantID, creative.ApprovalRoles...)
			}})

	// Webhook handlers — Meta app credentials are platform-level (MF_META_*),
	// shared across all tenants; per-tenant link is Tenant.meta_page_id.
	metaWebhookHandler := webhooks.NewMetaHandler(leadService, webhooks.MetaConfig{
		DB:            sqlDB,
		AppSecret:     cfg.Meta.AppSecret,
		VerifyToken:   cfg.Meta.VerifyToken,
		AllowUnsigned: cfg.App.Environment == "development",
		Secret:        meta.PlatformSecret(entClient, keyProvider, cfg.Meta.AppSecret),
		Inbox:         &webhooks.InboxStore{DB: entClient, Logger: logger.Named("webhooks.inbox")},
	}, logger)
	tiktokWebhookHandler := webhooks.NewTikTokHandler(leadService, webhooks.TikTokConfig{
		DB:            sqlDB,
		SharedSecret:  cfg.TikTok.WebhookSecret,
		SigningSecret: cfg.TikTok.SigningSecret,
		AllowUnsigned: cfg.App.Environment == "development",
	}, logger)

	// Testimonial CRUD + public reader for /p/{slug}
	// Customers send testimonials through the public link; photos and videos go to the private
	// media store, and the daily caps sit beside the booking guard's.
	testimonialHandler := testimonials.NewHandler(entClient, logger).
		WithStore(mediaStore).
		WithGuard(testimonials.NewSubmitGuard(ratelimit.NewQuota(redisClient), testimonials.DefaultSubmitCaps)).
		// An uploaded (compressed) video can be a testimonial's video (owner 2026-12-01).
		WithUploads(mediaStore, creative.NewService(entClient, logger).UploadedVideoFile)
	// Search terms, the Business Profile through the tenant's connection in MarketFlow and Google
	// reviews (growth plan Phase 6). Changes need the owner or an admin.
	seoHandler := &seo.Handler{DB: entClient, Logger: logger.Named("seo"), HasFeature: consumerFeatureGate,
		GBP:     gbp.New(entClient, keyProvider),
		Drafter: seo.AIDrafter{URL: cfg.CrossService.AIURL, Key: cfg.CrossService.InternalServiceKey},
		CanManage: func(ctx context.Context, tenantID uuid.UUID) bool {
			return rbacService.CallerHasAnyRole(ctx, tenantID, rbac.RoleTenantAdmin)
		}}
	tenantProfileHandler := tenant.NewHandler(entClient, logger)
	// One cache for the public profile reads and the profile saves that drop them (Sprint 7 #58).
	publicProfileCache := sharedcache.New(redisClient, logger)
	tenantProfileHandler.ProfileCache = publicProfileCache
	// Owner 2026-11-14: only the approving roles change the AI label.
	tenantProfileHandler.CanApprove = func(ctx context.Context, tenantID uuid.UUID) bool {
		return rbacService.CallerHasAnyRole(ctx, tenantID, creative.ApprovalRoles...)
	}
	// Forms that feed a KES engine (the Creative Plan quote) read treasury's rate for the
	// tenant's currency; never the configured default.
	tenantProfileHandler.KESPer = fxRates.KESPer
	// The settings other services own, with their last sync and Sync now.
	tenantProfileHandler.Sources = settingSources(entClient, fxRates, tenantSyncer, subsClient,
		notifications.New(notifications.Config{BaseURL: cfg.CrossService.NotificationsURL, APIKey: cfg.CrossService.InternalServiceKey}),
		creative.DefaultWhatsAppTemplateConfig().StatusTTL)
	// The settings page shows the platform's lead filter words read only (MF_LEAD_FILTER_*).
	tenantProfileHandler.PlatformLeadFilter = func() map[string][]string { return leads.PlatformLeadFilter().ByKind() }
	tenantMembersHandler := tenant.NewMembersHandler(rbacService, entClient, cfg.Security.AuthServiceURL, cfg.CrossService.InternalServiceKey, logger)
	// Register MarketFlow's own SSO roles (marketflow_admin, marketflow_member, marketflow_reviewer)
	// so invites can grant them: in the background with bounded retries (internal/rolesync), never
	// blocking the start; it stops with the app's context.
	newRoleSync(cfg.Security.AuthServiceURL, cfg.CrossService.InternalServiceKey, logger).Start(ctx)

	// One presence across every connected platform (growth plan Phase 7): auth-api's record through
	// the shared tenant cache, the brand voice, the approved bios and the action-link resolver.
	presenceHandler := &presence.Handler{Svc: presence.Wire(presence.Wiring{
		DB: entClient, Keys: keyProvider, MetaSecret: meta.PlatformSecret(entClient, keyProvider, cfg.Meta.AppSecret),
		Cache: publicProfileCache, AuthURL: cfg.Security.AuthServiceURL, Syncer: tenantSyncer, Brand: marketingOSService,
		Gate: adsGate, Portal: cfg.CrossService.PortalURL, AIURL: cfg.CrossService.AIURL, Key: cfg.CrossService.InternalServiceKey}),
		CanManage: func(r *http.Request, tid uuid.UUID) bool {
			return rbacService.CallerHasAnyRole(r.Context(), tid, creative.ApprovalRoles...)
		}, Logger: logger.Named("presence")}

	// Public handlers
	publicHandler := webhooks.NewPublicHandler(entClient, funnelService, leadService, meetingService, availabilitySvc, testimonialHandler, tenantSyncer, logger).
		// White label hides "Powered by Codevertex" (Business plan); fail closed, never the demo bypass.
		WithFeatureCheck(subsClient.StrictHasFeature).
		WithCache(publicProfileCache).
		WithBookingGuard(bookingGuard)
	// Booking (owner 2026-11-29): bookable hours follow the business's SSO opening hours (read
	// through the shared cache, 10 minutes), over which its own booking settings, meetings, Google
	// Calendar busy times and gap between meetings apply.
	bookingHours := func(ctx context.Context, tid uuid.UUID) (sharedcache.OpeningHours, *time.Location) {
		t, err := entClient.Tenant.Get(ctx, tid)
		if err != nil {
			return nil, nil
		}
		d, err := sharedcache.GetTenantDetails(ctx, publicProfileCache, cfg.Security.AuthServiceURL, t.Slug, 10*time.Minute)
		if err != nil {
			logger.Warn("booking: SSO opening hours not read; default hours", zap.String("tenant", t.Slug), zap.Error(err))
			tz := ""
			if t.Timezone != nil {
				tz = *t.Timezone
			}
			return nil, sharedcache.TimezoneLocation(tz)
		}
		return d.TenantOpeningHours(), d.TenantLocation()
	}
	bookingAvailability := meetings.NewAvailability(entClient, availabilitySvc, bookingHours)
	publicHandler.WithAvailability(bookingAvailability)
	// The AI's bookings go through the same settings and lock as the public page.
	meetingHandler.WithAvailability(bookingAvailability)

	// Tenant backups are made from the SSO client area (auth-api collects this service's
	// /api/v1/s2s/tenant-export); the platform pg_dumpall covers disaster recovery.

	// ── Router ────────────────────────────────────────────────────────────
	var requireAuth func(http.Handler) http.Handler
	if authMiddleware != nil {
		requireAuth = authMiddleware.RequireAuth
	}

	router := httpapi.NewRouter(httpapi.RouterDeps{
		Limiter: ratelimit.NewLimiter(redisClient, logger, "marketflow"),
		PublicLimits: httpapi.PublicLimits{Leads: cfg.Security.PublicLeadsPerMinute,
			Bookings: cfg.Security.PublicBookingsPerMinute, Events: cfg.Security.PublicEventsPerMinute,
			Reads: cfg.Security.PublicReadsPerMinute, Webhooks: cfg.Security.WebhooksPerMinute},
		Log:            logger,
		HealthHandler:  handlers.Health,
		MetricsHandler: promhttp.Handler(),
		TenantExport:   tenantExportHandler(sqlDB, cfg.CrossService.InternalServiceKey),
		LeadHandlers: httpapi.LeadHandlers{
			Create:         leadHandler.Create,
			List:           leadHandler.List,
			Get:            leadHandler.Get,
			Update:         leadHandler.Update,
			StopAutomation: leadHandler.StopAutomation,
			Delete:         leadHandler.Delete,
			Export:         leadHandler.Export,
			// Delete for good, with the lead's meetings and their Google Calendar events.
			DeletePermanent: leadHandler.DeletePermanent,
		},
		Presence: httpapi.PresenceHandlers{Get: presenceHandler.Get, Check: presenceHandler.Check, Push: presenceHandler.Push,
			DraftBios: presenceHandler.DraftBios, ApproveBio: presenceHandler.ApproveBio, SetAutosync: presenceHandler.SetAutosync,
			Google: presenceHandler.Google, GoogleCheck: presenceHandler.GoogleCheck, GoogleHoliday: presenceHandler.GoogleHoliday,
			SetWeeklyPost: presenceHandler.SetWeeklyPost},
		WhatsAppPoolAsk:  whatsapppool.Handler(&whatsapppool.Directory{DB: entClient, Log: logger,
			Accounts: whatsapppool.AuthAccounts(cfg.Security.AuthServiceURL, cfg.CrossService.InternalServiceKey)}, logger),
		ConsentReconfirm: httpapi.ConsentReconfirmHandlers{Preview: consentHandler.Preview, Start: consentHandler.Start,
			PublicView: consentHandler.PublicView, PublicAnswer: consentHandler.PublicAnswer},
		CustomerRecap: httpapi.CustomerRecapHandlers{PublicView: customerRecapHandler.PublicView,
			ContactPreview: customerRecapHandler.ContactPreview, BusinessView: customerRecapHandler.BusinessView},
		ContactHandlers: httpapi.ContactHandlers{
			Create:         contactHandler.Create,
			List:           contactHandler.List,
			Get:            contactHandler.Get,
			Update:         contactHandler.Update,
			Delete:         contactHandler.Delete,
			Get360:         contactHandler.Get360,
			GetByEmail:     contactHandler.GetByEmail,
			GetByPhone:     contactHandler.GetByPhone,
			UpsertByPhone:  contactHandler.UpsertByPhone,
			SearchInternal: contactHandler.SearchInternal,
			ReachInternal:  contactHandler.ReachInternal,

			BirthdaysInternal: contactHandler.BirthdaysInternal,

			BulkImport:        contactHandler.BulkImport,
			Merge:             contactHandler.Merge,
			UpdateInternal:    contactHandler.UpdateInternal,
			DeleteInternal:    contactHandler.DeleteInternal,
			GetInternal:       contactHandler.InternalGet,
			BatchInternal:     contactHandler.InternalBatch,
			PersonsReport:     contactHandler.PersonsReport,
			PersonsLink:       contactHandler.PersonsLink,
			IdentityStart:     contactHandler.StartIdentityChange,
			IdentityConfirm:   contactHandler.ConfirmIdentityChange,
			IdentityConflicts: contactHandler.IdentityConflicts,
			IdentityResolve:   contactHandler.ResolveIdentityConflict,
		},
		KnowledgeHandlers: httpapi.KnowledgeHandlers{
			CreateEntry: kbHandler.CreateEntry,
			ListEntries: kbHandler.ListEntries,
			GetEntry:    kbHandler.GetEntry,
			UpdateEntry: kbHandler.UpdateEntry,
			DeleteEntry: kbHandler.DeleteEntry,
			ImportCSV:   kbHandler.ImportCSV,

			ApproveSuggestion:  kbHandler.ApproveSuggestion,
			RejectSuggestion:   kbHandler.RejectSuggestion,
			InternalSuggestFAQ: kbHandler.InternalSuggestFAQ,
		},
		CampaignHandlers: httpapi.CampaignHandlers{
			Create:  campaignHandler.Create,
			List:    campaignHandler.List,
			Get:     campaignHandler.Get,
			Update:  campaignHandler.Update,
			Delete:  campaignHandler.Delete,
			Pause:   campaignHandler.Pause,
			Resume:  campaignHandler.Resume,
			SendSMS: campaignHandler.SendSMS,
			// The customers' Year in Review links (customer_year_recap).
			SendRecap:    campaignHandler.SendRecap,
			RecapOptions: campaignHandler.RecapOptions,
			// Delete for good (admins only).
			DeletePermanent: campaignHandler.DeletePermanent,
		},
		FunnelHandlers: httpapi.FunnelHandlers{
			Create:    funnelHandler.Create,
			List:      funnelHandler.List,
			Get:       funnelHandler.Get,
			Update:    funnelHandler.Update,
			Delete:    funnelHandler.Delete,
			Publish:   funnelHandler.Publish,
			Analytics: funnelAnalyticsHandler.GetAnalytics,
			Purge:     funnelHandler.Purge,
		},
		SequenceHandlers: httpapi.SequenceHandlers{
			Create:    sequenceHandler.Create,
			List:      sequenceHandler.List,
			Get:       sequenceHandler.Get,
			Update:    sequenceHandler.Update,
			Delete:    sequenceHandler.Delete,
			Analytics: sequenceHandler.Analytics,
		},
		MeetingHandlers: httpapi.MeetingHandlers{
			Create: meetingHandler.Create,
			List:   meetingHandler.List,
			Get:    meetingHandler.Get,
			Update: meetingHandler.Update,
			Delete: meetingHandler.Delete,
			// Reschedule with a reason (owner, 2026-12-01).
			Reschedule: meetingHandler.Reschedule,
			ListBlocks: meetingHandler.ListBlocks, CreateBlock: meetingHandler.CreateBlock, DeleteBlock: meetingHandler.DeleteBlock,
			// Settings > Booking (owner 2026-11-29).
			Availability:       meetingHandler.Availability,
			GetBookingSettings: meetingHandler.GetBookingSettings,
			PutBookingSettings: meetingHandler.PutBookingSettings,
		},
		WebhookHandlers: httpapi.WebhookHandlers{
			MetaVerify:            metaWebhookHandler.Verify,
			MetaLeadgen:           metaWebhookHandler.HandleLeadgen,
			NotificationsDelivery: publicHandler.NotificationsDelivery,
			TikTokLeads:           tiktokWebhookHandler.HandleLeads,
		},
		PublicHandlers: httpapi.PublicHandlers{
			GetProfile:         publicHandler.GetProfile,
			GetFunnel:          publicHandler.GetFunnel,
			RenderFunnel:       publicHandler.RenderFunnel,
			CreateLead:         publicHandler.PublicCreateLead,
			RecordProfileEvent: publicHandler.RecordProfileEvent,
			ListTestimonials:   publicHandler.ListTestimonials,
			FunnelStepView:     funnelAnalyticsHandler.RecordStepView,
			GetAvailability:    publicHandler.GetAvailability,
			CreateBooking:      publicHandler.CreateBooking,
			BookingOptions:     publicHandler.BookingOptions,
			BookingDays:        publicHandler.BookingDays,
			SitemapProfiles:    publicHandler.ListSitemapProfiles,
			SitemapFunnels:     publicHandler.ListSitemapFunnels,
		},
		TenantSyncer: tenantSyncer,
		TenantProfileHandlers: httpapi.TenantProfileHandlers{
			Get:    tenantProfileHandler.GetProfile,
			Update: tenantProfileHandler.UpdateProfile,
			// The business types an owner can pick, with descriptions (Sprint 7 #32).
			BusinessTypes: tenantProfileHandler.ListBusinessTypes,
			LeadFilter:    tenantProfileHandler.GetLeadFilter,
			LeadResponse:  tenantProfileHandler.GetLeadResponse,
			LeadScoring:   tenantProfileHandler.GetLeadScoring, PutLeadScoring: tenantProfileHandler.PutLeadScoring, ResetLeadScoring: tenantProfileHandler.ResetLeadScoring,
			RunAds:     tenantProfileHandler.GetRunAds,
			KESRate:    tenantProfileHandler.GetKESRate,
			Sources:    tenantProfileHandler.ListSources,
			SyncSource: tenantProfileHandler.SyncSource,
			// notifications-api's fallback phone for platform broadcasts (23 Dec 2026).
			WhatsAppNumbersInternal: tenantProfileHandler.WhatsAppNumbersInternal,
		},
		TenantMemberHandlers: httpapi.TenantMemberHandlers{
			List:       tenantMembersHandler.ListMembers,
			Invite:     tenantMembersHandler.InviteMember,
			UpdateRole: tenantMembersHandler.UpdateMemberRole,
			Remove:     tenantMembersHandler.RemoveMember,
		},
		SEOHandlers: httpapi.SEOHandlers{
			Insights: seoHandler.GetInsights, LinkProfile: seoHandler.LinkProfile, UnlinkProfile: seoHandler.UnlinkProfile,
			ProfilePerformance: seoHandler.GetProfilePerformance, ListReviews: seoHandler.ListReviews,
			SaveDraft: seoHandler.SaveDraft, SendReply: seoHandler.SendReply, Redraft: seoHandler.Redraft,
			ReviewSettings: seoHandler.PutReviewSettings, SearchThemes: seoHandler.GetSearchThemes,
			IndexNowKey: seoHandler.GetIndexNowKey,
		},
		TestimonialHandlers: httpapi.TestimonialHandlers{
			List:    testimonialHandler.List,
			Create:  testimonialHandler.Create,
			Update:  testimonialHandler.Update,
			Delete:  testimonialHandler.Delete,
			Approve: testimonialHandler.Approve,
			Reject:  testimonialHandler.Reject,
			Video:   testimonialHandler.AttachUpload,
			Submit:  testimonialHandler.PublicSubmit,
		},
		ShortLinkHandlers: httpapi.ShortLinkHandlers{
			Create:   shortLinkHandler.Create,
			List:     shortLinkHandler.List,
			Redirect: shortLinkHandler.Redirect,
		},
		AnalyticsHandlers: httpapi.AnalyticsHandlers{
			Dashboard:       analyticsHandler.Dashboard,
			TenantAudit:     auditHandler.ListTenant,
			PlatformUsage:   analyticsHandler.PlatformUsage,
			PlatformAudit:   auditHandler.ListPlatform,
			CampaignMetrics: analyticsHandler.CampaignMetrics,
			SequenceMetrics: analyticsHandler.SequenceMetrics,
			ProfileMetrics:  analyticsHandler.ProfileMetrics,
			ROI:             analyticsHandler.ROI,
			Report:          analyticsHandler.Report,
		},
		IntegrationsHandlers: httpapi.IntegrationsHandlers{
			AvailableIntegrations:             integrationsHandler.AvailableIntegrations,
			GoogleAuthorize:                   integrationsHandler.GoogleAuthorize,
			GoogleCallback:                    integrationsHandler.GoogleCallback,
			UpdateGoogleCalendarBusinessHours: integrationsHandler.UpdateGoogleCalendarBusinessHours,
			MetaAuthorize:                     integrationsHandler.MetaAuthorize,
			MetaCallback:                      integrationsHandler.MetaCallback,
			MetaDataDeletion:                  integrationsHandler.MetaDataDeletion,
			MetaDeauthorize:                   integrationsHandler.MetaDeauthorize,
			MetaDeletionStatus:                integrationsHandler.MetaDeletionStatus,
			TikTokAuthorize:                   integrationsHandler.TikTokAuthorize,
			TikTokCallback:                    integrationsHandler.TikTokCallback,
			TikTokCreatorAuthorize:            integrationsHandler.TikTokCreatorAuthorize,
			TikTokCreatorCallback:             integrationsHandler.TikTokCreatorCallback,
			TikTokBusinessAuthorize:           integrationsHandler.TikTokBusinessAuthorize,
			TikTokBusinessCallback:            integrationsHandler.TikTokBusinessCallback,
			TikTokConnectAll:                  integrationsHandler.TikTokConnectAll,
			YouTubeAuthorize:                  integrationsHandler.YouTubeAuthorize,
			YouTubeCallback:                   integrationsHandler.YouTubeCallback,
			GoogleAdsAuthorize:                integrationsHandler.GoogleAdsAuthorize,
			GoogleAdsCallback:                 integrationsHandler.GoogleAdsCallback,
			SearchConsoleAuthorize:            integrationsHandler.SearchConsoleAuthorize,
			SearchConsoleCallback:             integrationsHandler.SearchConsoleCallback,
			GoogleBusinessAuthorize:           integrationsHandler.GoogleBusinessAuthorize,
			GoogleBusinessCallback:            integrationsHandler.GoogleBusinessCallback,
			GoogleBusinessLocations:           integrationsHandler.GoogleBusinessLocations,
			GoogleBusinessChooseLocation:      integrationsHandler.GoogleBusinessChooseLocation,
			GoogleBusinessPush:                integrationsHandler.GoogleBusinessPush,
			ListTenant:                        integrationsHandler.ListTenant,
			SetPageWebsite:                    integrationsHandler.SetPageWebsite,
			DisconnectTenant:                  integrationsHandler.DisconnectTenant,
		},
		AdminTenantsHandlers: httpapi.AdminTenantsHandlers{
			List: adminTenantsHandler.List,
		},
		AdminCostReport:      costReportHandler.CostReport,
		AdminFollowUpBacklog: worker.FollowUpBacklogHandler(entClient, logger.Named("leads.follow_up_backlog")),
		AdminFLPOfficialPhotos: &creative.OfficialPhotoRefresher{DB: entClient, Pictures: brandImagesSvc,
			Logger: logger.Named("creative.flp_official_photos")},
		AdminBrandImagesLinkShared: brandImagesSvc.LinkSharedHandler,
		AdminResourcePools: poolAdminRoutes(&creative.PoolAdmin{DB: entClient, Store: mediaStore,
			PlatformSlug: cfg.Security.PlatformTenant, Logger: logger.Named("creative.resource_pools")}),
		AdminProviderHandlers: httpapi.AdminProviderHandlers{
			Configure:   platformProviderHandler.ConfigureProvider,
			List:        platformProviderHandler.ListProviders,
			GetSettings: platformProviderHandler.GetProviderSettings,
			Resolve:     platformProviderHandler.ResolveProvider,
			SyncModels:  platformProviderHandler.SyncModels,
			Test:        platformProviderHandler.TestProvider,
			Deactivate:  platformProviderHandler.DeactivateProvider,
			Defaults:    platformProviderHandler.ListProviderDefaults,
			SetDefault:  platformProviderHandler.SetProviderDefault,
			Balances:    platformProviderHandler.ProviderBalances,
			Billing:     platformProviderHandler.ProviderBilling,
			// The model behind each media tier (media_routes.go).
			MediaRoutes:      platformProviderHandler.GetMediaRoutes,
			PatchMediaRoutes: platformProviderHandler.PatchMediaRoutes,
			FalPricing:       platformProviderHandler.FalPricing,
			ModelPrices:      platformProviderHandler.ModelPrices,
			ClipTrials:       platformProviderHandler.ClipTrials,
			StartClipTrial:   platformProviderHandler.StartClipTrial,
		},
		AdminServiceConfigHandlers: httpapi.AdminServiceConfigHandlers{
			ListPlatform:   serviceConfigHandler.ListPlatformSettings,
			UpsertPlatform: serviceConfigHandler.UpsertPlatformSetting,
			ListTenant:     serviceConfigHandler.ListTenantSettings,
			UpsertTenant:   serviceConfigHandler.UpsertTenantSetting,
			DeleteTenant:   serviceConfigHandler.DeleteTenantSetting,
		},
		AdminEncryptionKeyHandlers: httpapi.AdminEncryptionKeyHandlers{
			Get: encryptionKeyHandler.GetEncryptionKey,
			Set: encryptionKeyHandler.SetEncryptionKey,
		},
		EndpointHandlers: httpapi.EndpointHandlers{
			List: endpointHandler.List, Decide: endpointHandler.Decide, Scan: endpointHandler.Scan, InternalTools: endpointHandler.InternalTools,
		},
		InternalLeadHandlers: httpapi.InternalLeadHandlers{
			IngestFromService: leadHandler.IngestFromService,
			List:              leadHandler.ListInternal,
			Stats:             leadHandler.StatsInternal,
			Get:               leadHandler.GetInternal,
			Patch:             leadHandler.PatchInternal,
			Delete:            leadHandler.DeleteInternal,
			Import:            leadHandler.ImportInternal,
		},
		InternalServiceKey: cfg.Subscriptions.APIKey,
		ResolveTenantSlug: func(ctx context.Context, slug string) (uuid.UUID, error) {
			t, err := entClient.Tenant.Query().Where(enttenant.SlugEQ(slug), enttenant.StatusEQ("active")).Only(ctx)
			if err != nil {
				return uuid.Nil, err
			}
			return t.ID, nil
		},
		DealHandlers: httpapi.DealHandlers{
			Create:   dealHandler.Create,
			List:     dealHandler.List,
			Get:      dealHandler.Get,
			Update:   dealHandler.Update,
			Move:     dealHandler.Move,
			MarkWon:  dealHandler.MarkWon,
			MarkLost: dealHandler.MarkLost,
			Delete:   dealHandler.Delete,
			// Line items link to the tenant's prices; the board sums stages in its currency.
			PriceOptions: dealHandler.PriceOptions,
			Totals:       dealHandler.Totals,
		},
		PipelineHandlers: httpapi.PipelineHandlers{
			Create:      pipelineHandler.Create,
			List:        pipelineHandler.List,
			Get:         pipelineHandler.Get,
			Update:      pipelineHandler.Update,
			Delete:      pipelineHandler.Delete,
			CreateStage: pipelineHandler.CreateStage,
			UpdateStage: pipelineHandler.UpdateStage,
			DeleteStage: pipelineHandler.DeleteStage,
		},
		AccountHandlers: httpapi.AccountHandlers{
			Create:       accountHandler.Create,
			List:         accountHandler.List,
			Get:          accountHandler.Get,
			Update:       accountHandler.Update,
			Delete:       accountHandler.Delete,
			ListContacts: accountHandler.ListContacts,
		},
		ActivityHandlers: httpapi.ActivityHandlers{
			Log:             activityHandler.Log,
			GetTimeline:     activityHandler.GetTimeline,
			LeadTimeline:    activityHandler.ListForEntity("lead"),
			ContactTimeline: activityHandler.ListForEntity("contact"),
			DealTimeline:    activityHandler.ListForEntity("deal"),
		},
		SuggestionHandlers: httpapi.SuggestionHandlers{
			List:    activityHandler.ListSuggestions,
			Dismiss: activityHandler.DismissSuggestion,
		},
		TaskHandlers: httpapi.TaskHandlers{
			Create:   taskHandler.Create,
			List:     taskHandler.List,
			Get:      taskHandler.Get,
			Update:   taskHandler.Update,
			Complete: taskHandler.Complete,
			Delete:   taskHandler.Delete,
		},
		CustomFieldHandlers: httpapi.CustomFieldHandlers{
			CreateDef:        customFieldHandler.CreateDef,
			ListDefs:         customFieldHandler.ListDefs,
			UpdateDef:        customFieldHandler.UpdateDef,
			DeleteDef:        customFieldHandler.DeleteDef,
			SetLeadValues:    customFieldHandler.SetValues("lead"),
			GetLeadValues:    customFieldHandler.GetValues("lead"),
			SetContactValues: customFieldHandler.SetValues("contact"),
			GetContactValues: customFieldHandler.GetValues("contact"),
			SetDealValues:    customFieldHandler.SetValues("deal"),
			GetDealValues:    customFieldHandler.GetValues("deal"),
		},
		CustomAgentHandlers: httpapi.CustomAgentHandlers{
			Create:            customAgentHandler.Create,
			List:              customAgentHandler.List,
			Get:               customAgentHandler.Get,
			Update:            customAgentHandler.Update,
			Delete:            customAgentHandler.Delete,
			ListRuns:          customAgentHandler.ListRuns,
			TriggerRun:        customAgentHandler.TriggerRun,
			Templates:         customAgentHandler.Templates,
			HireTemplate:      customAgentHandler.HireTemplate,
			PutAutopilot:      customAgentHandler.PutAutopilot,
			RollbackAutopilot: customAgentHandler.RollbackAutopilot,
			DryRunAutopilot:   customAgentHandler.DryRunAutopilot,
			GetAutoPublish:    customAgentHandler.GetAutoPublish,
			GetAutopilotPlan:  customAgentHandler.GetAutopilotPlan,
			PutAutoPublish:    customAgentHandler.PutAutoPublish,
			AutopilotPosts:    autopublishHandler.Posts,
			AutopilotVeto:     autopublishHandler.Veto,
			AutopilotVetoJob:  autopublishHandler.VetoJob,
			PublicVetoView:    autopublishHandler.PublicView,
			PublicVetoPost:    autopublishHandler.PublicVeto,

			// The autopilot dashboard: drafts waiting for the owner and the last 7 days (Sprint 20).
			AutopilotDashboard: customAgentHandler.GetAutopilotDashboard,

			// Agent proposals and the content planner (Sprint 20 #83, #84).
			ListProposals:            customAgentHandler.ListProposals,
			ApproveProposal:          customAgentHandler.ApproveProposal,
			DismissProposal:          customAgentHandler.DismissProposal,
			PutPlanner:               customAgentHandler.PutPlanner,
			InternalCreateProposal:   customAgentHandler.InternalCreateProposal,
			InternalCampaignInsights: customAgentHandler.InternalCampaignInsights,
		},
		OnboardingHandlers: httpapi.OnboardingHandlers{
			Checklist: onboardingHandler.Checklist,
			Dismiss:   onboardingHandler.Dismiss,
			Draft:     onboardingHandler.Draft,
			MarkStep:  onboardingHandler.MarkStep,
			// Platform owner: fill empty defaults from each tenant's own sources (seed.go).
			SeedTenant: onboardingHandler.SeedTenant,
			SeedAll:    onboardingHandler.SeedAll,
		},
		BrandImageHandlers: httpapi.BrandImageHandlers{
			List:       brandImagesHandler.List,
			Upload:     brandImagesHandler.Upload,
			Delete:     brandImagesHandler.Delete,
			Update:     brandImagesHandler.Update,
			ImportSite: brandImagesHandler.ImportSite,

			ListFaces: brandImagesHandler.ListFaces, SwitchFaces: brandImagesHandler.SwitchFaces,
			AddFace: brandImagesHandler.AddFace, RemoveFace: brandImagesHandler.RemoveFace,
		},
		MarketingOSHandlers: httpapi.MarketingOSHandlers{
			GetBrandContext:     marketingOSHandler.GetBrandContext,
			PutBrandContext:     marketingOSHandler.PutBrandContext,
			ListTeam:            marketingOSHandler.ListTeam,
			PutTeamMember:       marketingOSHandler.PutTeamMember,
			GetSettings:         marketingOSHandler.GetSettings,
			PutSettings:         marketingOSHandler.PutSettings,
			InternalContext:     marketingOSHandler.InternalContext,
			BusinessFacts:       marketingOSHandler.InternalBusinessFacts,
			Results:             marketingOSHandler.InternalResults,
			SetupTeam:           marketingOSHandler.SetupTeam,
			InternalSetupTeam:   marketingOSHandler.InternalSetupTeam,
			ListTeamRuns:        marketingOSHandler.ListTeamRuns,
			InternalKeepTeamRun: marketingOSHandler.InternalKeepTeamRun,
			FindComplaints:      marketingOSHandler.FindComplaints,
			GetResearch:         marketingOSHandler.GetResearch,
			PutCompetitorDomain: marketingOSHandler.PutCompetitorDomain,
			PutPlay:             marketingOSHandler.PutPlay,

			// Brand context suggestions from the weekly research feed.
			ListBrandSuggestions:   marketingOSHandler.ListBrandSuggestions,
			ApproveBrandSuggestion: marketingOSHandler.ApproveBrandSuggestion,
			DismissBrandSuggestion: marketingOSHandler.DismissBrandSuggestion,

			TodayPrompts: todayPromptsHandler.Get,
		},
		LearningHandlers: httpapi.LearningHandlers{
			Phrases: learningHandler.Phrases,
			Record:  learningHandler.Record,
		},
		CreativeHandlers: httpapi.CreativeHandlers{
			Downloaded:        creativeHandler.Downloaded,
			DownloadFile:      creativeHandler.DownloadFile,
			ListBriefs:        creativeHandler.ListBriefs,
			SearchOfferings:   creativeHandler.SearchOfferings,
			AdTemplates:       creativeHandler.AdTemplates,
			VideoDefaults:     creativeHandler.VideoDefaults,
			CreateBrief:       creativeHandler.CreateBrief,
			StartUpload:       creativeHandler.StartUpload,
			ListUploads:       creativeHandler.ListUploads,
			InputSpace:        creativeHandler.InputSpace,
			KeepInput:         creativeHandler.KeepInput,
			PreviewSettings:   creativeHandler.PreviewSettings,
			CompleteUpload:    creativeHandler.CompleteUpload,
			GetBrief:          creativeHandler.GetBrief,
			UpdateBrief:       creativeHandler.UpdateBrief,
			LeadPage:          creativeHandler.LeadPage,
			AssetCandidates:   creativeHandler.AssetCandidates,
			FindMoreAssets:    creativeHandler.FindMoreAssets,
			GenerateAssets:    creativeHandler.GenerateAssets,
			CreateVersion:     creativeHandler.CreateVersion,
			GetVersion:        creativeHandler.GetVersion,
			Approve:           creativeHandler.Approve,
			Discard:           creativeHandler.Discard,
			DeleteBrief:       creativeHandler.DeleteBrief,
			DeleteVersion:     creativeHandler.DeleteVersion,
			RestoreVersion:    creativeHandler.RestoreVersion,
			Revise:            creativeHandler.Revise,
			Correct:           creativeHandler.Correct,
			Extend:            creativeHandler.Extend,
			CreateMotion:      creativeHandler.CreateMotion,
			MotionIdea:        creativeHandler.MotionIdea,
			CreateVideoAd:     creativeHandler.CreateVideoAd,
			UpdateScript:      creativeHandler.UpdateScript,
			RenderVideoAd:     creativeHandler.RenderVideoAd,
			VideoBudget:       creativeHandler.VideoBudget,
			RetryVideoAd:      creativeHandler.RetryVideoAd,
			Redraw:            creativeHandler.Redraw,
			MakeStoryboard:    creativeHandler.MakeStoryboard,
			ApproveStoryboard: creativeHandler.ApproveStoryboard,
			ReviseVideoAd:     creativeHandler.ReviseVideoAd,
			ChangeScene:       creativeHandler.ChangeScene,
			HookVariant:       creativeHandler.HookVariant,
			StoryCover:        creativeHandler.StoryCover,
			QuoteVideoAd:      creativeHandler.QuoteVideoAd,
			CaptionContacts:   creativeHandler.CaptionContacts,
			PostPreset:        creativeHandler.PostPresetFor,
			TeaserSeries:      creativeHandler.TeaserSeries,
			StorySeries:       creativeHandler.StorySeries,
			SeriesBoard:       creativeHandler.SeriesBoard,
			TextCard:          creativeHandler.TextCard,
			RecomposeEndCard:  creativeHandler.RecomposeEndCardPreview,
			ResetSettings:     creativeHandler.ResetSettings,
			JobCallback:       creativeHandler.JobCallback,
			OSTurnEvent:       creativeHandler.OSTurnEvent,
			CreateReviewLink:  creativeHandler.CreateReviewLink,
			RevokeReviewLinks: creativeHandler.RevokeReviewLinks,
			OpenReview:        creativeHandler.OpenReview,
			ListPPBApprovals:  creativeHandler.ListPPBApprovals,
			SetPPBApproval:    creativeHandler.SetPPBApproval,
			BriefPPBApproval:  creativeHandler.BriefPPBApproval,
			ListShares:        videoShareHandler.List,
			ShareVideos:       videoShareHandler.Videos,
			GetShare:          videoShareHandler.Get,
			RequestShare:      videoShareHandler.Request,
			OfferShare:        videoShareHandler.Offer,
			ShareCode:         videoShareHandler.Code,
			ApproveShare:      videoShareHandler.Approve,
			DeclineShare:      videoShareHandler.Decline,
			RevokeShare:       videoShareHandler.Revoke,
		},
		AdsHandlers: httpapi.AdsHandlers{
			BoostPreset: adsHandler.BoostPresetFor, BoostAudience: adsHandler.BoostAudienceFor,
			AdAccounts:  adsHandler.AdAccounts, SetAdAccount: adsHandler.SetAdAccount,
			Accounts: adsHandler.Accounts, CreateKES: adsHandler.CreateKESAccount, Quote: adsHandler.Quote, BudgetCheck: adsHandler.BudgetCheck, BoostReview: adsHandler.BoostReview, GeoCities: adsHandler.GeoCities, Boost: adsHandler.Boost,
			Get: adsHandler.Get, ConfirmPaid: adsHandler.ConfirmPaid, Retry: adsHandler.Retry, ChangeGoal: adsHandler.ChangeGoal, ChangeText: adsHandler.ChangeText, Pause: adsHandler.Pause, Resume: adsHandler.Resume, ResumeAd: adsHandler.ResumeAd,
			BoostOTP:       adsHandler.BoostOTP,
			GoogleAccounts: googleAdsHandler.Accounts, GoogleCampaigns: googleAdsHandler.Campaigns,
			GoogleConversionActions: googleAdsHandler.ConversionActions, GoogleSetMapping: googleAdsHandler.SetMapping,
			Campaigns: adCampaignsHandler.List, CampaignDetail: adCampaignsHandler.Get,
			CampaignPause: adCampaignsHandler.Pause, CampaignResume: adCampaignsHandler.Resume, CampaignEnd: adCampaignsHandler.End,
			CampaignBudget: adCampaignsHandler.GetBudget, CampaignBudgetChange: adCampaignsHandler.ChangeBudget,
			OSTurnBoostQuote: adsHandler.OSTurnBoostQuote, OSTurnBoost: adsHandler.OSTurnBoost, OSTurnBoostOTP: adsHandler.OSTurnBoostOTP,
			Plan: adsHandler.Plan, Run: adsHandler.Run, RunOTP: adsHandler.RunOTP, RunDone: adsHandler.TikTokDone,
			OSTurnRunPlan: adsHandler.OSTurnRunPlan, OSTurnRun: adsHandler.OSTurnRun, OSTurnRunOTP: adsHandler.OSTurnRunOTP,
		},
		AdsSetupHandlers: httpapi.AdsSetupHandlers{List: adsSetupHandler.List, Get: adsSetupHandler.Get, Fix: adsSetupHandler.Fix, Confirm: adsSetupHandler.Confirm,
			OptimiseLog: adsSetupHandler.OptimiseLog, OptimiseUndo: adsSetupHandler.OptimiseUndo, OptimiseApprove: adsSetupHandler.OptimiseApprove,
			OptimiseDismiss: adsSetupHandler.OptimiseDismiss, OptimiseNow: adsSetupHandler.OptimiseNow,
			OptimiseRetry: adsSetupHandler.OptimiseRetry, OptimiseDelete: adsSetupHandler.OptimiseDelete,
			VideoTest: adsSetupHandler.VideoTest, SetCampaignVideos: adsSetupHandler.SetCampaignVideos,
			InternalLeadReady: adsSetupHandler.InternalLeadReady, GoogleLeadForm: adsSetupHandler.GoogleLeadForm,
			GoogleAssets: adsSetupHandler.GoogleAssets, GetPreferences: adsSetupHandler.GetPreferences,
			PutPreferences: adsSetupHandler.PutPreferences, GoogleCampaignSetup: adsSetupHandler.GoogleCampaignSetup,
				CampaignLeadPage: adsSetupHandler.CampaignLeadPage,
			LibraryUsage: adsetup.LibraryUsage(libraryGuard)},
		InboxHandlers: httpapi.InboxHandlers{
			List:    inboxHandler.List,
			Reply:   inboxHandler.Reply,
			Handled: inboxHandler.Handled,
			Promote: inboxHandler.Promote,
			Hide:    inboxHandler.Hide,
			Delete:  inboxHandler.Delete,
			// Private replies need pages_messaging (Facebook) and instagram_manage_messages
			// (Instagram); until App Review grants them, Meta refuses and the item says so.
			PrivateReply: inboxHandler.PrivateReply,
		},
		PublishingHandlers: httpapi.PublishingHandlers{
			Accounts:           publishingHandler.Accounts,
			Schedule:           publishingHandler.Schedule,
			Prepare:            publishingHandler.Prepare,
			List:               publishingHandler.List,
			Cancel:             publishingHandler.Cancel,
			Retry:              publishingHandler.Retry,
			Move:               publishingHandler.Move,
			Update:             publishingHandler.Update,
			Delete:             publishingHandler.Delete,
			DeleteFromPlatform: publishingHandler.DeleteFromPlatform,
			SetAudience:        publishingHandler.SetAudience,
			OSTurnPublish:      publishingHandler.OSTurnPublish,
			OSTurnPostPlan:     publishingHandler.OSTurnPostPlan,
			PostPlan:           publishingHandler.PostPlanFor,
			TikTokCreatorInfo:  publishingHandler.TikTokCreatorInfo,
			YouTubePlaylists:   publishingHandler.YouTubePlaylists,
			TikTokWebhook:      publishingHandler.TikTokWebhook,
			BestTimes:          publishingHandler.BestTimes,
			SaveBestTimes:      publishingHandler.SaveBestTimes,
			UploadQuote:        publishingHandler.UploadQuote,
		},
		SegmentHandlers: httpapi.SegmentHandlers{
			Create:       segmentHandler.Create,
			List:         segmentHandler.List,
			Get:          segmentHandler.Get,
			Update:       segmentHandler.Update,
			Delete:       segmentHandler.Delete,
			Evaluate:     segmentHandler.Evaluate,
			ListInternal: segmentHandler.ListInternal,
		},
		RequireAuthHandler:   requireAuth,
		CallerSync:           rbacService.SyncMiddleware,
		WriteGate:            rbacService.WriteGate,
		OutletView:           outletview.Middleware(entClient),
		MyAccess:             rbacService.MyAccess,
		RequirePlatformOwner: requirePlatformOwner(authMiddleware),
		PlanFeature:          planGate.Feature,
		PlanRoom:             planGate.Room,
		PlanIntegration:      planIntegration,
		TrackLeadCreated:     usagePub.TrackUsage("leads_captured"),
		TrackCampaignCreated: usagePub.TrackUsage("campaigns_active"),
		TrackMeetingBooked:   usagePub.TrackUsage("meetings_booked"),
		AllowedOrigins:       cfg.HTTP.AllowedOrigins,
		EnforceTenantHeader:  cfg.Security.EnforceTenantHeader,
	})

	// ── HTTP Server ───────────────────────────────────────────────────────
	server := &http.Server{
		Addr:              fmt.Sprintf("%s:%d", cfg.HTTP.Host, cfg.HTTP.Port),
		Handler:           router,
		ReadTimeout:       cfg.HTTP.ReadTimeout,
		ReadHeaderTimeout: cfg.HTTP.ReadHeaderTimeout,
		WriteTimeout:      cfg.HTTP.WriteTimeout,
		IdleTimeout:       cfg.HTTP.IdleTimeout,
	}

	return &App{
		cfg:                  cfg,
		logger:               logger,
		entClient:            entClient,
		db:                   sqlDB,
		redis:                redisClient,
		natsConn:             natsConn,
		outboxPublisher:      outboxPub,
		tenantConsumer:       tenantConsumer,
		subscriptionConsumer: subscriptionConsumer,
		providerManager:      providerMgr,
		rbacService:          rbacService,
		usagePublisher:       usagePub,
		httpServer:           server,
	}, nil
}

// requirePlatformOwner creates middleware that restricts access to platform owners.
//
// SEC-3 (auth-client v0.10.0): a tenant superuser/admin is NOT a platform owner and must
// not reach platform-default provider config / decrypted-secret resolve / platform usage.
// Interactive (JWT) principals must therefore be claims.IsPlatformOwner. Service-to-service
// callers authenticated via the platform X-API-Key (claims.IsService — e.g. marketflow-ai
// and the worker bootstrapping their provider clients via /admin/providers/resolve) remain
// allowed, since the platform key is itself a trusted platform credential.
func requirePlatformOwner(authMw *authclient.AuthMiddleware) func(http.Handler) http.Handler {
	if authMw == nil {
		return nil
	}
	return platformOwnerGate
}

// platformOwnerGate admits platform owners to every /admin route. A service key (the internal
// key is shared across the platform) reaches only GET /admin/providers/resolve, the read that
// marketflow-ai and the worker bootstrap from; configure, deactivate, service config, tenants,
// usage and audit need a signed-in platform owner (audit MF #4).
func platformOwnerGate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		claims, ok := authclient.ClaimsFromContext(r.Context())
		if !ok || claims == nil {
			httpapi.Error(w, http.StatusUnauthorized, "unauthorized", "authentication required", nil)
			return
		}
		if claims.IsPlatformOwner {
			next.ServeHTTP(w, r)
			return
		}
		if claims.IsService && r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/admin/providers/resolve") {
			next.ServeHTTP(w, r)
			return
		}
		httpapi.Error(w, http.StatusForbidden, "forbidden", "platform owner access required", nil)
	})
}

// Run starts the HTTP server.
func (a *App) Run() error {
	a.logger.Info("starting HTTP server", zap.String("addr", a.httpServer.Addr))
	return a.httpServer.ListenAndServe()
}

// Shutdown gracefully stops the HTTP server and closes resources.
func (a *App) Shutdown(ctx context.Context) error {
	shutdownErr := a.httpServer.Shutdown(ctx)

	if a.tenantConsumer != nil {
		a.tenantConsumer.Stop()
	}

	if a.subscriptionConsumer != nil {
		a.subscriptionConsumer.Stop()
	}

	if a.outboxPublisher != nil {
		a.outboxPublisher.Stop()
	}
	if a.natsConn != nil {
		a.natsConn.Drain()
		a.natsConn.Close()
	}
	if err := a.entClient.Close(); err != nil {
		a.logger.Warn("failed to close ent client", zap.Error(err))
		if shutdownErr == nil {
			shutdownErr = err
		}
	}
	if a.db != nil {
		if err := a.db.Close(); err != nil {
			a.logger.Warn("failed to close database", zap.Error(err))
			if shutdownErr == nil {
				shutdownErr = err
			}
		}
	}
	if err := a.redis.Close(); err != nil {
		a.logger.Warn("failed to close redis client", zap.Error(err))
		if shutdownErr == nil {
			shutdownErr = err
		}
	}
	return shutdownErr
}
