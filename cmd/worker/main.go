// Package main is the entrypoint for the marketflow worker binary.
//
// Responsibilities:
//   - Consume NATS JetStream subjects:
//     nurture.step.due    → dispatch via notifications-api, advance enrollment
//     embedding.requested → KB embedding pipeline (Ollama)
//     chat.completed      → audit sink
//     lead.created        → auto-enrol the lead in the tenant's default nurture sequence
//   - Run a periodic scheduler that publishes `nurture.step.due` for enrollments
//     whose next_step_at has elapsed.
//   - Expose /healthz for k8s liveness probes.
//
// Ships in the same Docker image as marketflow-api (cmd/api + cmd/worker split).
// The container entrypoint starts the worker in the background before exec'ing
// the API.
package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync/atomic"

	sharedcache "github.com/Bengo-Hub/cache"
	ratelimit "github.com/Bengo-Hub/shared-ratelimit"
	"github.com/bengobox/marketflow-api/internal/platform/fieldsuggest"
	"github.com/bengobox/marketflow-api/internal/platform/fxrate"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/Bengo-Hub/httpware/objectstore"
	"github.com/bengobox/marketflow-api/internal/encryption"
	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/integrations/gbp"
	"github.com/bengobox/marketflow-api/internal/integrations/gcal"
	"github.com/bengobox/marketflow-api/internal/integrations/google"
	"github.com/bengobox/marketflow-api/internal/integrations/meta"
	"github.com/bengobox/marketflow-api/internal/integrations/tiktok"
	"github.com/bengobox/marketflow-api/internal/modules/adcampaigns"
	"github.com/bengobox/marketflow-api/internal/modules/adinterests"
	"github.com/bengobox/marketflow-api/internal/modules/admin"
	"github.com/bengobox/marketflow-api/internal/modules/adsetup"
	"github.com/bengobox/marketflow-api/internal/modules/adsmanager"
	"github.com/bengobox/marketflow-api/internal/modules/autopublish"
	"github.com/bengobox/marketflow-api/internal/modules/brandimages"
	"github.com/bengobox/marketflow-api/internal/modules/consentreconfirm"
	"github.com/bengobox/marketflow-api/internal/modules/creative"
	"github.com/bengobox/marketflow-api/internal/modules/custom_agents"
	"github.com/bengobox/marketflow-api/internal/modules/dealpricing"
	"github.com/bengobox/marketflow-api/internal/modules/endpoints"
	"github.com/bengobox/marketflow-api/internal/modules/funnels"
	"github.com/bengobox/marketflow-api/internal/modules/inbox"
	"github.com/bengobox/marketflow-api/internal/modules/knowledge"
	"github.com/bengobox/marketflow-api/internal/modules/leads"
	"github.com/bengobox/marketflow-api/internal/modules/marketingos"
	"github.com/bengobox/marketflow-api/internal/modules/meetings"
	"github.com/bengobox/marketflow-api/internal/modules/onboarding"
	"github.com/bengobox/marketflow-api/internal/modules/presence"
	"github.com/bengobox/marketflow-api/internal/modules/publishing"
	"github.com/bengobox/marketflow-api/internal/modules/tenant"
	"github.com/bengobox/marketflow-api/internal/modules/tenantmerge"
	"github.com/bengobox/marketflow-api/internal/modules/todayprompts"
	"github.com/bengobox/marketflow-api/internal/modules/videoshare"
	"github.com/bengobox/marketflow-api/internal/notifications"
	"github.com/bengobox/marketflow-api/internal/platform/adtier"
	"github.com/bengobox/marketflow-api/internal/platform/compliance"
	platformevents "github.com/bengobox/marketflow-api/internal/platform/events"
	"github.com/bengobox/marketflow-api/internal/platform/library"
	"github.com/bengobox/marketflow-api/internal/platform/publicweb"
	"github.com/bengobox/marketflow-api/internal/platform/shareddefaults"
	"github.com/bengobox/marketflow-api/internal/platform/subscriptions"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
	"github.com/bengobox/marketflow-api/internal/worker"
	"github.com/google/uuid"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"go.uber.org/zap"

	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/bengobox/marketflow-api/internal/platform/outletview"
)

// workerSignalSubjects are the marketflow-internal work-signal subjects the worker
// stream must bind IN ADDITION to the outbox-published marketflow.> events. No other
// stream binds these prefixes, so extending this stream is conflict-free.
var workerSignalSubjects = []string{
	"marketflow.>",
	"nurture.>",
	"crm.>",
	"embedding.>",
	"chat.>",
	"lead.>",
	"conversion.>", // conversion.occurred from the purchase consumers' outbox rows (Meta CAPI, Google Ads)
}

// ensureWorkerStream creates the worker stream when missing, or reconciles an existing
// stream's subject set by MERGING the required bindings into it (never rewriting the
// rest of the config — prod streams carry retention/replica settings that must survive).
func ensureWorkerStream(ctx context.Context, js jetstream.JetStream, name string) error {
	s, err := js.Stream(ctx, name)
	if err != nil {
		_, cErr := js.CreateStream(ctx, jetstream.StreamConfig{
			Name:     name,
			Subjects: workerSignalSubjects,
			Storage:  jetstream.FileStorage,
			MaxAge:   72 * time.Hour,
		})
		return cErr
	}
	cfg := s.CachedInfo().Config
	have := make(map[string]bool, len(cfg.Subjects))
	for _, subj := range cfg.Subjects {
		have[subj] = true
	}
	missing := false
	for _, subj := range workerSignalSubjects {
		if !have[subj] {
			cfg.Subjects = append(cfg.Subjects, subj)
			missing = true
		}
	}
	if !missing {
		return nil
	}
	_, err = js.UpdateStream(ctx, cfg)
	return err
}

func main() {
	logger, _ := zap.NewProduction()
	defer logger.Sync()

	cfg, err := worker.LoadConfig()
	if err != nil {
		log.Fatalf("load config: %v", err)
	}
	subscriptions.SetDemoPlan(cfg.DemoPlanCode)
	subscriptions.SetLogger(logger.Named("subscriptions"))

	startedAt := time.Now().UTC()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// Every background loop runs here: a panic restarts that loop only, and shutdown waits for them.
	jobs := sharedcache.NewJobs(ctx, logger.Named("jobs"))

	// Lease client for once-per-period scheduled work (this worker runs in every pod).
	rdb, rerr := sharedcache.NewRedis(ctx, sharedcache.RedisConfig{
		Addr: cfg.Redis.Addr, Password: cfg.Redis.Password, DB: cfg.Redis.DB, TLS: cfg.Redis.EnableTLS,
	})
	if rerr != nil {
		logger.Warn("worker: redis not reachable at startup; scheduled jobs skip until it is", zap.Error(rerr))
	}
	sharedcache.SetLeaseClient(rdb)
	// WhatsApp reply buttons, lists and media (Sprint 17): the 24-hour window and media limits.
	waRichCfg, werr := creative.WhatsAppConfigFromEnv(os.Getenv)
	if werr != nil {
		logger.Warn("whatsapp rich sends: using the defaults", zap.Error(werr))
	}
	// The utility templates for outside the window (MF_WA_TPL_*), sent only once Meta approved them.
	waTplCfg, terr := creative.WhatsAppTemplateConfigFromEnv(os.Getenv)
	if terr != nil {
		logger.Warn("whatsapp templates: using the defaults", zap.Error(terr))
	}

	// The database: one pool, used by Ent and by the raw SQL queries (pgvector, cost report). Without
	// POSTGRES_URL (a local run) the scheduler and the enrolment stay off.
	var entClient *ent.Client
	var rawDB *sql.DB
	if cfg.Database.URL != "" {
		rawDB, err = worker.OpenDB(ctx, cfg.Database, logger)
		if err != nil {
			log.Fatalf("worker database: %v", err)
		}
		entClient = ent.NewClient(ent.Driver(entsql.OpenDB(dialect.Postgres, rawDB)))
		outletview.Register(entClient)
		shareddefaults.Watch(ctx, entClient, time.Minute, logger)
		defer entClient.Close() // closes the pool too
		logger.Info("ent client ready")
	} else {
		logger.Warn("POSTGRES_URL unset: scheduler and enrolment are off")
	}

	// NATS
	nc, err := nats.Connect(cfg.NATS.URL, platformevents.Options("marketflow-worker", logger.Named("nats"))...)
	if err != nil {
		log.Fatalf("nats: %v", err)
	}

	js, err := jetstream.New(nc)
	if err != nil {
		log.Fatalf("jetstream: %v", err)
	}

	// Ensure the worker's own stream captures the marketflow-internal work-signal
	// subjects (nurture.>/crm.>/embedding.>/chat.>/lead.>) in addition to the
	// outbox-published marketflow.> events — no other stream binds them, so without
	// this every JS publish of a work signal fails and durable consumers have
	// nothing to bind to. Cross-service subjects (ordering./pos./treasury.) are NOT
	// bound here; the registry binds those consumers to their owning streams.
	if err := ensureWorkerStream(ctx, js, cfg.NATS.Stream); err != nil {
		log.Fatalf("ensure %s stream: %v", cfg.NATS.Stream, err)
	}

	// The shared object storage: Studio files, brand pictures and uploads.
	mediaStore, err := objectstore.New("marketflow", objectstore.FromEnv())
	if err != nil {
		logger.Warn("object storage unavailable; creative draft purge off", zap.Error(err))
	}

	// Provider-secret key: DB-first (platform ServiceConfig), then the same env key the API uses.
	// This worker runs in the API pod, so MF_SECURITY_ENCRYPTION_KEY is the API's own value.
	keys := encryption.NewKeyProvider(entClient, os.Getenv("MF_SECURITY_ENCRYPTION_KEY"))
	reg := worker.NewRegistry(cfg, entClient, rawDB, keys, logger)
	reg.WithRedis(rdb)
	// Running campaigns' budgets (plan section O): the budget guard pauses a campaign at the limit
	// or end MarketFlow holds for it, and the assistant's Approve and Not now buttons act on raises
	// waiting for approval. An approval whose rate cannot be read uses the Run ads cap as converted
	// when the change was asked for.
	var budgetSvc *adcampaigns.Service
	if entClient != nil {
		budgetNotif := notifications.New(notifications.Config{BaseURL: cfg.Notifications.URL, APIKey: cfg.Notifications.APIKey, AuthToken: cfg.Notifications.Token})
		notices := &adcampaigns.Notifier{DB: entClient, RDB: rdb, Notif: budgetNotif, AppURL: cfg.API.PortalURL, Logger: logger.Named("budget-notice"),
			WA: creative.NewPlatformWhatsApp(entClient, budgetNotif, cfg.PlatformTenant, "marketflow-worker").WithRich(rdb, waRichCfg).WithTemplates(waTplCfg, logger)}
		// Budget moves between a Run ads plan's Google and TikTok parts (Sprint 19, rebalance.go)
		// need treasury's rates and the plan's automatic optimiser feature.
		budgetGate := adtier.FromClient(subscriptions.NewClient(subscriptions.Config{ServiceURL: cfg.Subscriptions.URL, APIKey: cfg.Subscriptions.APIKey}))
		if budgetGate != nil {
			budgetGate.Exempt = adtier.ExemptTenants(entClient, cfg.PlatformTenant)
		}
		budgetFX := fxrate.New(cfg.TreasuryURL, cfg.CrossServiceKey, cfg.PlatformTenant, sharedcache.New(rdb, logger))
		budgetSvc = adcampaigns.New(entClient, keys, meta.NewClient("").WithSecret(meta.PlatformSecret(entClient, keys, os.Getenv("MF_META_APP_SECRET"))),
			tiktok.NewClient(), sharedcache.New(rdb, logger), logger).
			WithBudget(adcampaigns.BudgetDeps{KESPer: budgetFX.KESPer, Notify: notices.Pending, Reached: notices.Reached, Moved: notices.Moved,
				AutoOK: func(ctx context.Context, tid uuid.UUID) bool { return budgetGate.Has(ctx, tid, adtier.AutoOptimise) }})
		budgetGuard := &adcampaigns.Guard{Svc: budgetSvc, Claim: sharedcache.ClaimOnce, Logger: logger.Named("budget-guard")}
		jobs.Go("budget-guard", budgetGuard.Run)
		// Campaign deletes a platform has not done yet are asked again until they are (end_later.go).
		jobs.Go("ads-finish-deletes", budgetGuard.RunDeletes)
		// The daily presence drift check (growth plan Phase 7): one claim a day, a call budget per
		// run (presence.drift.max_calls), automatic sync only with the setting and the plan feature.
		jobs.Go("presence-drift", (&presence.Job{Svc: presence.Wire(presence.Wiring{DB: entClient, Keys: keys,
			MetaSecret: meta.PlatformSecret(entClient, keys, os.Getenv("MF_META_APP_SECRET")),
			Cache:      sharedcache.New(rdb, logger), AuthURL: cfg.AuthServiceURL, Syncer: tenant.NewSyncer(entClient, logger),
			Brand: marketingos.NewService(entClient, nil, logger), Gate: budgetGate, Portal: cfg.API.PortalURL,
			AIURL: cfg.API.MarketFlowAIURL, Key: cfg.CrossServiceKey}),
			Claim: sharedcache.ClaimOnce, Logger: logger.Named("presence-drift")}).Run)
		// Consent check (owner 2026-12-01): sends the requests an admin started, in batches under
		// the daily cap (service config contacts.consent_reconfirm), one replica per turn.
		jobs.Go("consent-reconfirm", (&consentreconfirm.Job{Claim: sharedcache.ClaimOnce, Svc: &consentreconfirm.Service{DB: entClient, Notif: budgetNotif,
			Links:  consentreconfirm.NewLinks(encryption.KeyFromEnv(os.Getenv("MF_SECURITY_ENCRYPTION_KEY"))),
			AppURL: cfg.API.PortalURL, Logger: logger.Named("consent-reconfirm")}}).Run)
		// Leads from a Google ad click (gclid) without a campaign are matched to it through
		// click_view, so the campaign page counts them (owner report 2026-12-01).
		jobs.Go("lead-attribution", func(ctx context.Context) {
			worker.RunLeadAttribution(ctx, entClient, worker.GoogleClickResolver(budgetSvc), logger)
		})
	}
	// The learning loop (Sprint 20 #78): which hooks, video types and offerings convert, for the
	// content planner and the team; one replica a period, daily by default.
	if entClient != nil {
		jobs.Go("learning-loop", (&worker.LearningLoop{DB: entClient, Claim: sharedcache.ClaimOnce, Logger: logger.Named("learning-loop")}).Run)
	}
	// Custom agents that run on events (new lead, lead qualified) or a schedule.
	var agentSvc *custom_agents.Service
	var leadAlerts *worker.NewLeadAlertHandler
	// autoSetup is the auto-optimiser's handler, made with the schedulers below; the WhatsApp
	// assistant approves Google Ads changes through it ("YES <code>" replies to the Monday summary).
	var autoRef atomic.Pointer[adsetup.Handler]
	adDecide := func(ctx context.Context, tenantID, changeID uuid.UUID, who string) (adsetup.Change, error) {
		h := autoRef.Load()
		if h == nil {
			return adsetup.Change{}, errors.New("the optimiser is still starting")
		}
		return h.Decide(ctx, tenantID, changeID, "approve", who)
	}
	if entClient != nil {
		agentSvc = custom_agents.NewService(entClient, logger, custom_agents.WithNATS(nc))
		reg.Add(worker.NewAgentEventTriggers(agentSvc, logger)...)
		// WhatsApp assistant on the platform number (Sprint 17): verified MarketFlow users only,
		// and only messages marketflow-ai's gate confirms are marketing requests.
		// Stock-driven boosts (Sprint 20): out of stock pauses the item's ads, back in stock resumes.
		reg.Add(worker.NewStockAdsHandlers(entClient, worker.NewBoostOps(entClient, keys,
			meta.NewClient("").WithSecret(meta.PlatformSecret(entClient, keys, os.Getenv("MF_META_APP_SECRET"))),
			notifications.New(notifications.Config{BaseURL: cfg.Notifications.URL, APIKey: cfg.Notifications.APIKey, AuthToken: cfg.Notifications.Token}),
			cfg.API.PortalURL, logger), logger)...)
		// Rule triggers (Sprint 20): agents that opted in draft an ad on a new item or a newly
		// published testimonial, at most one a day each, through the same runner and checks.
		ruleRunner := worker.NewAutopilotRunner(entClient,
			notifications.New(notifications.Config{BaseURL: cfg.Notifications.URL, APIKey: cfg.Notifications.APIKey, AuthToken: cfg.Notifications.Token}),
			cfg.API.PortalURL, logger).WithForecast(custom_agents.NewCreditForecaster(cfg.API.MarketFlowAIURL, cfg.API.InternalServiceKey)).
			WithAutoPublishGate(worker.AutopilotGate(cfg, entClient)).WithLapsedHook(reg.AutopilotLapsed()).
			WithAdFunds(worker.AdFunds(entClient, keys)).
			// The Studio's picture picker, bound below once it is built.
			WithAssetPicker(reg.AutopilotPicker().Pick)
		// "Made for you today" (plan item 55): autopilot runs read the day's ideas from Redis, and
		// a new catalogue item or a research scan drops the cached set so it is written again.
		worker.SetTodayIdeas(rdb)
		todayChanged := func(ctx context.Context, tenantID uuid.UUID) { todayprompts.Invalidate(ctx, rdb, tenantID) }
		reg.Add(worker.NewNewItemAdsHandler(entClient, ruleRunner, logger).WithChangeHook(todayChanged))
		reg.Add(worker.NewTestimonialAdsHandler(entClient, ruleRunner, logger))
		// Google's new-review push (marketflow.gbp_review.received): the tenant's reviews are read
		// at once, the same sync as the daily job below.
		reg.Add(worker.NewGBPReviewsDaily(entClient, keys, cfg,
			subscriptions.NewClient(subscriptions.Config{ServiceURL: cfg.Subscriptions.URL, APIKey: cfg.Subscriptions.APIKey}).ConsumerHasFeature,
			sharedcache.ClaimOnce, logger).Handler())
		// A customer's testimonial waits for review: email the admins, WhatsApp the business.
		reg.Add(worker.NewTestimonialReceivedHandler(entClient,
			notifications.New(notifications.Config{BaseURL: cfg.Notifications.URL, APIKey: cfg.Notifications.APIKey, AuthToken: cfg.Notifications.Token}),
			cfg.PlatformTenant, cfg.API.PortalURL, logger))
		// Knowledge base sync (Sprint 25): item events keep synced entries current.
		reg.Add(worker.NewKBItemHandlers(entClient, knowledge.NewSync(entClient, rawDB), logger)...)
		// Erasure in maskani (privacy.party_anonymised): delete the CRM contact only when no other
		// service still links it, else strip it to a minimal record (owner decision 2026-11-11).
		// An erased person's Google Calendar invites go too (Google keeps their email on each).
		reg.Add(worker.NewPartyAnonymisedHandler(entClient, cfg.API.CRMLinkServices, cfg.CrossServiceKey, logger).
			WithCalendarRemover(meetings.NewService(entClient, gcal.NewSyncer(entClient, keys, logger), logger).RemoveCalendarEvent))
		// Tenant merge (auth.tenant.merge.requested): a business merged into another as one of its
		// outlets brings its customers along; the merged business's row is synced from auth first.
		mergeTenants := tenant.NewSyncer(entClient, logger)
		reg.Add(worker.NewTenantMergeHandler(tenantmerge.New(entClient, func(ctx context.Context, id uuid.UUID, slug string) error {
			_, err := mergeTenants.GetOrSync(ctx, id, slug)
			return err
		}, logger), logger))
		// Opt-outs taken by notifications-api, and the deletion of a whole business: both wait on
		// their stream while the worker is away.
		reg.Add(worker.NewUnsubscribeHandler(entClient, logger))
		reg.Add(worker.NewTenantPurgeHandler(rawDB, mediaStore,
			worker.NewPlatformAlert(entClient, notifications.New(notifications.Config{BaseURL: cfg.Notifications.URL, APIKey: cfg.Notifications.APIKey, AuthToken: cfg.Notifications.Token}),
				cfg.AuthServiceURL, cfg.CrossServiceKey, cfg.PlatformTenant, logger).Send, logger))
		// Click-to-WhatsApp attribution (Sprint 18): the ad click id on the lead, once.
		reg.Add(worker.NewWhatsAppReferralHandler(entClient, logger))
		// Contact enricher (Sprint 10): a new or changed contact's profile from the business's own
		// records, no AI and no paid source, so no credits.
		reg.Add(worker.NewContactEnricherHandlers(entClient, logger)...)
		// New-lead email to the business (owner 2026-11-24): every lead; a burst within the alert
		// window goes out together in one email, sent by the lead response job below.
		leadAlerts = worker.NewNewLeadAlertHandler(entClient, rdb,
			notifications.New(notifications.Config{BaseURL: cfg.Notifications.URL, APIKey: cfg.Notifications.APIKey, AuthToken: cfg.Notifications.Token}),
			cfg.API.PortalURL, logger)
		reg.Add(leadAlerts)
		waAssistant := worker.NewWhatsAppAssistantHandler(entClient, rdb,
			notifications.New(notifications.Config{BaseURL: cfg.Notifications.URL, APIKey: cfg.Notifications.APIKey, AuthToken: cfg.Notifications.Token}),
			cfg.AuthServiceURL, cfg.CrossServiceKey,
			cfg.API.MarketFlowAIURL, cfg.API.InternalServiceKey, cfg.API.PortalURL, cfg.PlatformTenant, logger).
			WithRich(waRichCfg, cfg.API.SignupURL, cfg.API.SignupReplyEvery).
			WithBudgetApprovals(func(ctx context.Context, tenantID, id uuid.UUID, action, by string) error {
				_, err := budgetSvc.BudgetAction(ctx, tenantID, id, action, by)
				return err
			}).
			WithAdApprovals(adDecide)
		reg.Add(waAssistant)
		// Leads writing to a tenant's own number: timeline, new to contacted, assistant answer.
		reg.Add(worker.NewWhatsAppTenantInboundHandler(waAssistant))
		// A WhatsApp Buy credits purchase was paid: marketflow-ai resumes what waited (Sprint 17).
		reg.Add(worker.NewWhatsAppTopupPaidHandler(cfg.API.MarketFlowAIURL, cfg.API.InternalServiceKey,
			creative.NewPlatformWhatsApp(entClient,
				notifications.New(notifications.Config{BaseURL: cfg.Notifications.URL, APIKey: cfg.Notifications.APIKey, AuthToken: cfg.Notifications.Token}),
				cfg.PlatformTenant, "marketflow-worker").WithRich(rdb, waRichCfg), logger))
	}
	// The nurture scheduler is built before the consumers start, so the lead.created handler can
	// kick it: an instant follow-up step (delay 0) then goes out within seconds, not a tick later.
	var sched *worker.Scheduler
	if entClient != nil {
		sched = worker.NewScheduler(entClient, nc, cfg.Scheduler, logger)
		reg.SetNurtureKick(sched.Kick)
	}
	if err := reg.RegisterAll(ctx, js); err != nil {
		log.Fatalf("register consumers: %v", err)
	}
	logger.Info("consumers registered", zap.Int("count", reg.Count()))

	// ── Scheduler ─────────────────────────────────────────────────────────
	if entClient != nil {
		jobs.Go("nurture-scheduler", sched.Run)
		reeng := worker.NewReEngagement(entClient,
			time.Duration(cfg.Scheduler.ReengagementIntervalHours)*time.Hour,
			time.Duration(cfg.Scheduler.ReengagementDormantDays)*24*time.Hour,
			logger,
		)
		jobs.Go("re-engagement", reeng.Run)

		// Converted leads join the tenant's "lead.converted" sequence (e.g. Ask for a testimonial).
		jobs.Go("converted-enrol", worker.NewConvertedEnrol(entClient, logger).Run)
		// Qualified leads whose deal was missed when they were saved.
		tenant.PlatformCurrency = os.Getenv("MF_MONEY_DEFAULT_CURRENCY")
		leadDeals := leadDealService(entClient, rdb, cfg.PlatformTenant, logger)
		jobs.Go("lead-deals", func(ctx context.Context) { worker.RunLeadDeals(ctx, entClient, leadDeals, logger) })

		// Lead response (owner, 2026-11-24): every tenant's copy of the default follow-up, the
		// batched team alerts and the business-hours reminders for leads nobody contacted.
		jobs.Go("lead-response", worker.NewLeadResponse(entClient,
			notifications.New(notifications.Config{BaseURL: cfg.Notifications.URL, APIKey: cfg.Notifications.APIKey, AuthToken: cfg.Notifications.Token}),
			leadAlerts, cfg.API.PortalURL, logger).Run)

		// Chat transcript retention (30 days after last activity by default).
		jobs.Go("chat-retention", worker.NewChatRetention(entClient, cfg.Scheduler.ChatRetentionDays, logger).Run)

		// Daily ConnectedAccount token check: records when Meta tokens must be renewed, marks
		// dead ones expired and emails the tenant's admins to reconnect.
		tokenNotif := notifications.New(notifications.Config{
			BaseURL:   cfg.Notifications.URL,
			APIKey:    cfg.Notifications.APIKey,
			AuthToken: cfg.Notifications.Token,
		})
		jobs.Go("connected-token-health", worker.NewConnectedTokenHealth(entClient, keys, tokenNotif, cfg.API.PortalURL, logger).
			// The reconnect notice on WhatsApp too: in the window as text, outside it as the approved
			// mf_integration_reconnect template, else email only (Sprint 14 and 17).
			WithWhatsApp(rdb, creative.NewPlatformWhatsApp(entClient, tokenNotif, cfg.PlatformTenant, "marketflow-worker").
				WithRich(rdb, waRichCfg).WithTemplates(waTplCfg, logger)).
			Run)

		// A summary of every finished Vera widget conversation to the tenant's admins, the
		// platform copied by notifications-api's CC (owner, 7 December 2026).
		jobs.Go("chat-summaries", worker.NewChatSummaries(entClient, tokenNotif, cfg.API.PortalURL, logger).Run)
		// A visitor Vera handed to the team: the business is told within a minute (chat_handoff.go).
		jobs.Go("chat-handoffs", worker.NewChatHandoffs(entClient, tokenNotif, logger).Run)

		// Marketing OS daily brief: 06:30 tenant time, once per tenant per day, to
		// the tenant's admins. Numbers from marketflow-api, wording from marketflow-ai.
		jobs.Go("daily-brief", worker.NewDailyBrief(entClient, marketingos.NewService(entClient, nil, logger), tokenNotif,
			cfg.API.MarketFlowAIURL, cfg.API.InternalServiceKey, cfg.API.PortalURL, logger).
			// Also on WhatsApp to assistant users: in the window as text, outside it as the
			// approved mf_daily_brief template, else email only (Sprint 17).
			WithWhatsApp(rdb, creative.NewPlatformWhatsApp(entClient, tokenNotif, cfg.PlatformTenant, "marketflow-worker").
				WithRich(rdb, waRichCfg).WithTemplates(waTplCfg, logger)).
			Run)

		// Scheduled custom agents: daily or weekly at the tenant's local time.
		jobs.Go("agent-schedules", worker.NewAgentSchedules(entClient, agentSvc, logger).Run)

		// Contact enricher daily sweep: from 02:00 tenant time, contacts never enriched and
		// profiles older than a week, once per tenant per day.
		jobs.Go("contact-enricher", worker.NewContactEnricherSweep(entClient, logger).Run)

		// The SSO account's business profile (auth-api owns it; cached reads).
		ssoProfiles := tenant.NewSyncer(entClient, logger)

		// Testimonials the tenant's website shows, read once a week and stored pending review.
		jobs.Go("website-testimonials", worker.NewWebsiteTestimonialSweep(entClient,
			notifications.New(notifications.Config{BaseURL: cfg.Notifications.URL, APIKey: cfg.Notifications.APIKey, AuthToken: cfg.Notifications.Token}),
			cfg.API.PortalURL, logger).
			WithSSOWebsite(func(ctx context.Context, slug string) string {
				p, err := ssoProfiles.AuthProfile(ctx, slug)
				if err != nil {
					return ""
				}
				return p.Website
			}).Run)

		// Ad-insights polling cron (Meta campaigns only today). Resolver
		// pulls the tenant's Meta page token from ProviderSetting at query
		// time; falls back to the Tenant.meta_access_token legacy field
		// when the ProviderSetting row is missing.
		tokenResolver := worker.NewMetaTokenResolver(entClient, keys, logger)
		// Hourly (Sprint 18): insights reach Meta's ads rate limits fast, and an hour is fine-grained
		// enough for auto-pause. Boosts are read with their own ad-account token.
		metaSecret := meta.PlatformSecret(entClient, keys, os.Getenv("MF_META_APP_SECRET"))
		boostOps := worker.NewBoostOps(entClient, keys, meta.NewClient("").WithSecret(metaSecret), tokenNotif, cfg.API.PortalURL, logger)
		insights := worker.NewAdInsights(entClient, time.Hour, tokenResolver.Resolve, logger).
			WithMetaSecret(metaSecret).
			WithBoosts(boostOps.AdToken, boostOps.Pause).
			WithAccounts(boostOps.AccountToken).
			WithLimitNotice(worker.NewPublishFailureNotice(entClient, tokenNotif, cfg.API.PortalURL, logger).Limit).
			WithOptimiser(boostOps.OptimiserNotice)
		jobs.Go("ad-insights", insights.Run)

		// How Google processed the conversions sent through the Data Manager API (plan item 67).
		jobs.Go("conversion-diagnostics", worker.NewConversionDiagnostics(entClient, keys, logger).Run)
		// The daily results of Run ads' Google campaigns, beside Meta's (plan item 69).
		jobs.Go("google-ad-metrics", worker.NewGoogleAdMetrics(entClient, keys, logger).Run)

		// Follow-up tasks for leads and deals nobody has touched for days (crm_followups.go).
		jobs.Go("crm-follow-ups", worker.NewCRMFollowUps(entClient, logger).
			WithWriter(&fieldsuggest.Client{URL: cfg.API.MarketFlowAIURL, Key: cfg.API.InternalServiceKey}).Run)
		// Agent runs that a restart cut off are ended, so none shows as running for good.
		jobs.Go("agent-run-reaper", worker.NewAgentRunReaper(entClient, logger).Run)

		// SLA breaches are ticketing-api's: it marks them and publishes ticketing.sla.<kind>,
		// which notifications-api turns into alerts. The old cron here called a ticketing route
		// that never existed (GET /internal/tickets) and only ever got 401, so it is gone.

		// Meeting prep: every 5 min, emails the organizer a brief 25 to 35 min before
		// each meeting, with AI talking points when marketflow-ai answers in time.
		jobs.Go("meeting-prep", worker.NewMeetingPrepAgent(entClient, tokenNotif, cfg.API.MarketFlowAIURL,
			cfg.API.InternalServiceKey, cfg.API.PortalURL, logger.Named("agent.meeting-prep")).Run)

		// Creative Studio: makes queued posters through marketflow-ai, and deletes
		// draft files whose time is up (hourly) from the shared object storage.
		// Renders use the tenant's brand images through short-lived signed links.
		brandImagesCfg, cfgErr := brandimages.ConfigFromEnv(os.Getenv)
		if cfgErr != nil {
			logger.Warn("brand image limits: using the defaults", zap.Error(cfgErr))
		}
		// Organic publishing (Sprint 16): posts approved videos to connected accounts. Each
		// platform stays off until its ProviderSetting publishing/<platform>_enabled switch is
		// set, after its app review passes.
		pubStore := &publishing.EntStore{DB: entClient, Keys: keys, CanReframe: cfg.API.MarketFlowAIURL != "",
			// A poster outside Instagram's shapes goes there as its 4:5 fit copy (photo_fit.go).
			CanFitPhoto: mediaStore != nil && mediaStore.Enabled()}

		// Ad autopilot veto window (Sprint 20, owner 2026-11-14): an auto_publish agent's video goes
		// storyboard, render and an organic post after the window, through the Studio's own charges,
		// refunds, daily render cap and the agent's monthly ceiling. The Renderer hands each settled
		// step on; the sweep catches anything missed and closes ended windows.
		renderLinks := brandimages.NewLinker(mediaStore, brandImagesCfg.RenderLinkTTL)
		// The business facts and website pages behind the setting brief and the end card contacts.
		crawlerReader := marketingos.NewCrawlerReader(cfg.API.CrawlerURL, cfg.API.InternalServiceKey)
		// The head office address and contacts come from auth-api (it owns tenants and outlets).
		placeFacts := marketingos.NewService(entClient, nil, logger).WithPageReader(crawlerReader).
			WithAccountFacts(tenant.NewSyncer(entClient, logger).AccountFacts)
		// {{profile_link}} in automatic replies and follow-ups (marketingos.ReplyLink, owner 2026-12-08).
		// A storefront link goes out only when the plan has online ordering and inventory has an item
		// for sale (owner, 2026-12-08). The plan check fails open on an outage; the item check does not.
		replySubs := subscriptions.NewClient(subscriptions.Config{ServiceURL: cfg.Subscriptions.URL, APIKey: cfg.Subscriptions.APIKey})
		replyItems := creative.NewOfferings(cfg.API.InventoryURL, cfg.API.InternalServiceKey, logger)
		worker.SetReplyLink(placeFacts.WithStorefrontCheck(func(ctx context.Context, tenantID uuid.UUID) bool {
			if !replySubs.ConsumerHasFeature(ctx, tenantID.String(), "online_ordering") {
				return false
			}
			items, err := replyItems.Search(ctx, tenantID, "", 1)
			return err == nil && len(items) > 0
		}), cfg.API.PortalURL)
		// The closing lead reply's contacts and directions come from the same facts: auth-api's
		// tenant profile first, then the website (owner, 10 December 2026).
		worker.SetBusinessFacts(placeFacts.BusinessFacts)
		// Lead, booking and hand-off alerts go to the tenant's own mailbox (leads.alert_email, else
		// its auth-api contact email) before its admins (owner, 10 December 2026).
		worker.SetAccountFacts(tenant.NewSyncer(entClient, logger).AccountFacts)
		afterUse := &creative.AfterUse{DB: entClient, Notify: creative.EmailAfterUse(entClient, tokenNotif, cfg.API.PortalURL, logger), Logger: logger}
		// An owner's upload is deleted as soon as its posts are out (owner, 2026-12-05).
		if mediaStore != nil && mediaStore.Enabled() {
			afterUse.Files = mediaStore
		}
		// The Studio's picture picker, built from the same sources as the API's (creative.NewPicker),
		// so the autopilot's videos start from the same ranking and preselection the owner sees.
		pickerImages := brandimages.NewService(entClient, mediaStore, brandImagesCfg, logger).
			WithShared(creative.SharedFiles(entClient, cfg.API.PortalURL)).
			WithInherited(creative.InheritedPictures(entClient, cfg.API.PortalURL)).
			// A kept social or stock copy counts toward the plan's library, as in the API.
			WithGuard(&library.Guard{DB: entClient, BrandImages: brandimages.Usage,
				Ents: library.EntsOf(subscriptions.NewClient(subscriptions.Config{ServiceURL: cfg.Subscriptions.URL, APIKey: cfg.Subscriptions.APIKey}))})
		// The catalogue (inventory, POS, website, own offers) for the picker and for ad links.
		workerOfferings := dealpricing.Offerings(entClient, dealpricing.Options{InventoryURL: cfg.API.InventoryURL, POSURL: cfg.API.POSURL,
			InternalKey: cfg.API.InternalServiceKey, PlatformTenant: cfg.PlatformTenant,
			Website: onboarding.NewWebsiteCatalog(cfg.API.WebsiteURL, sharedcache.New(rdb, logger)).WithPublicURL(cfg.API.WebsitePublicURL),
			Brand:   placeFacts}, logger)
		studioPicker := creative.NewPicker(creative.PickerSources{DB: entClient, Pictures: pickerImages,
			Links: brandimages.NewLinker(mediaStore, brandImagesCfg.ListLinkTTL).Links, Cache: sharedcache.New(rdb, logger),
			Offerings: workerOfferings,
			Social:    meta.NewClient("").WithSecret(metaSecret), SocialKeys: keys, Logger: logger})
		reg.AutopilotPicker().Set(studioPicker.Preselected)
		// The autopilot renders through a Studio with the same gates as the API's (plan feature,
		// AI credits, brand images, the daily cap), so a storyboard settled here starts its render
		// exactly as the Studio's Render button does.
		autopilotStudio := creative.NewService(entClient, logger).WithFeatureCheck(worker.VideoFeatures(cfg)).
			WithCreditBalance(creative.AICreditBalance(cfg.API.MarketFlowAIURL, cfg.API.InternalServiceKey)).
			WithBrandImagesMin(brandImagesCfg.Min).WithLinkedPictures(pickerImages).WithAssetPicker(studioPicker.Preselected).
			// A post nobody watches needs clean words: any doubt hands it to the owner.
			WithCompliance(compliance.New(entClient, cfg.API.MarketFlowAIURL, cfg.API.InternalServiceKey,
				sharedcache.New(rdb, logger), creative.RestrictedCategories, logger))
		if mediaStore != nil && mediaStore.Enabled() {
			autopilotStudio = autopilotStudio.WithFiles(mediaStore)
		}
		if rdb != nil {
			autopilotStudio = autopilotStudio.WithQuota(ratelimit.NewQuota(rdb))
		}
		// Captions carry the contacts and the lead page link, like the Studio's and WhatsApp's; end
		// cards show the link too.
		postKit := &creative.PostKit{Svc: creative.NewService(entClient, logger).WithLeadFunnels(funnels.NewService(entClient, logger).ForAds()),
			Search: workerOfferings.Search,
			Jobs: creative.NewRenderer(entClient, cfg.API.MarketFlowAIURL, cfg.API.InternalServiceKey, logger).
				WithFacts(placeFacts.BusinessFacts, crawlerReader),
			Base: cfg.API.PortalURL}
		// Each platform's post carries its own short link and CTA line (owner, 2026-11-29).
		pubStore.PlatformCaption = postKit.PlatformCaption
		autopilotPipeline := autopublish.New(autopublish.Deps{DB: entClient, Studio: autopilotStudio,
			Quoter: creative.NewRenderer(entClient, cfg.API.MarketFlowAIURL, cfg.API.InternalServiceKey, logger).WithBrandImages(renderLinks).
				WithFacts(placeFacts.BusinessFacts, crawlerReader),
			Publish: pubStore, Gate: worker.AutopilotGate(cfg, entClient), Notif: tokenNotif,
			Links:    autopublish.NewVetoLinks(encryption.KeyFromEnv(os.Getenv("MF_SECURITY_ENCRYPTION_KEY"))),
			AfterUse: afterUse, AppURL: cfg.API.PortalURL, Config: cfg.Autopilot, Logger: logger,
			Kit: postKit})
		// A run that finds the plan lapsed or new terms unaccepted cancels the waiting posts now.
		reg.AutopilotLapsed().Set(autopilotPipeline.AutoPublishLapsed)
		jobs.Go("autopilot-pipeline", autopilotPipeline.Run)

		// Device uploads used as generation inputs are recycled over the plan's level (input_recycle.go).
		inputGuard := &library.Guard{DB: entClient, BrandImages: brandimages.Usage,
			Ents: library.EntsOf(subscriptions.NewClient(subscriptions.Config{ServiceURL: cfg.Subscriptions.URL, APIKey: cfg.Subscriptions.APIKey}))}
		var inputFiles creative.FileDeleter
		if mediaStore != nil && mediaStore.Enabled() {
			inputFiles = mediaStore
		}
		inputs := creative.NewInputRecycler(entClient, inputGuard,
			brandimages.NewService(entClient, mediaStore, brandImagesCfg, logger).WithGuard(inputGuard), inputFiles, logger)
		jobs.Go("creative-renderer", creative.NewRenderer(entClient, cfg.API.MarketFlowAIURL, cfg.API.InternalServiceKey, logger).
			WithInputRecycler(inputs).
			WithBrandImages(renderLinks).WithFacts(placeFacts.BusinessFacts, crawlerReader).WithCardLink(postKit).
			// The fallback poll settles jobs too, so it sends a WhatsApp turn's messages as well.
			WithOSTurn(creative.NewWhatsAppTurnNotifier(cfg.API.MarketFlowAIURL, cfg.API.InternalServiceKey,
				creative.NewPlatformWhatsApp(entClient,
					notifications.New(notifications.Config{BaseURL: cfg.Notifications.URL, APIKey: cfg.Notifications.APIKey, AuthToken: cfg.Notifications.Token}),
					cfg.PlatformTenant, "marketflow-worker").WithRich(rdb, waRichCfg).WithTemplates(waTplCfg, logger), logger)).
			// An owner's uploaded video is encoded from a signed link to its original (upload.go).
			WithUploads(mediaStore).
			// A confirmed scene change settled by this poll renders as it does in the API.
			WithSceneRender(autopilotStudio).
			WithAutopilot(autopilotPipeline).Run)
		purger := creative.NewPurger(entClient, mediaStore, logger)
		faces := brandimages.NewService(entClient, mediaStore, brandImagesCfg, logger).WithFaceEnded(purger.EndFace)
		// Posted videos are re-checked hourly so their files go once the ads using them end.
		// Video shares whose time is up end first (a notice to both businesses), so a shared file is
		// kept exactly while a share needs it.
		shareSweep := &videoshare.Service{DB: entClient, Logger: logger.Named("videoshare"), Notify: tokenNotif, AppURL: cfg.API.PortalURL}
		jobs.Go("media-purge", purger.WithFaceSweep(faces.SweepFaces).WithAfterUse(afterUse).WithShareSweep(shareSweep.Sweep).Run)
		// Archived funnels past their tenant's window are deleted for good; the check interval is
		// the platform service-config funnels.purge_interval (hourly when unset).
		jobs.Go("funnel-purge", func(ctx context.Context) {
			funnels.NewService(entClient, logger).RunPurge(ctx,
				svcconfig.Duration(ctx, entClient, uuid.Nil, "funnels.purge_interval", time.Hour, 5*time.Minute, 24*time.Hour))
		})
		pubFacebook := publishing.NewFacebookReels(meta.GraphURL).WithProof(metaSecret).WithLogger(logger)
		pubInstagram := publishing.NewInstagramReels(meta.GraphURL).WithProof(metaSecret)
		pubYouTube := publishing.NewYouTubeShorts(publishing.YouTubeUploadBase, publishing.YouTubeAPIBase,
			os.Getenv("MF_PUBLISHING_YOUTUBE_PRIVACY"))
		// What each post got, read once a day, for the research plays (learning loop).
		jobs.Go("post-results", func(ctx context.Context) {
			worker.NewPostResults(entClient, pubStore.Account, logger, pubFacebook, pubInstagram, pubYouTube).Run(ctx, sharedcache.ClaimOnce)
		})
		pubRunner := publishing.NewRunner(pubStore, pubStore, pubStore,
			pubFacebook, pubInstagram, pubYouTube,
			publishing.NewTikTokDirect("https://open.tiktokapis.com", os.Getenv("MF_PUBLISHING_TIKTOK_PRIVACY"),
				os.Getenv("MF_PUBLISHING_TIKTOK_PULL") == "true").
				WithPullPrefix(os.Getenv("MF_PUBLISHING_TIKTOK_PULL_PREFIX")).
				WithAudited(entClient, worker.NewPlatformAlert(entClient, tokenNotif, cfg.AuthServiceURL, cfg.CrossServiceKey, cfg.PlatformTenant, logger).TikTokAudit),
			// Business Profile updates use the tenant's connection in MarketFlow (Phase 6).
			publishing.NewGoogleBusiness(gbp.New(entClient, keys)))
		if pubStore.CanReframe {
			// A landscape or square ad goes to Shorts, Reels and TikTok as its 9:16 copy, made once.
			pubRunner.WithReframer(&publishing.EntReframer{DB: entClient, AIURL: cfg.API.MarketFlowAIURL, ServiceKey: cfg.API.InternalServiceKey})
		}
		if pubStore.CanFitPhoto {
			pubRunner.PhotoFitter = &publishing.EntPhotoFitter{DB: entClient, Store: mediaStore}
		}
		// Paid ads (Sprint 18): moves confirmed boosts through PAUSED creation, review and funding.
		// Advantage+ creative features on new Meta ads: the platform row ads.meta.creative_features
		// ("video_auto_crop,inline_comment" by default, "off" for none), read at start.
		if v := strings.TrimSpace(svcconfig.Value(ctx, entClient, uuid.Nil, "ads.meta.creative_features")); v != "" {
			meta.CreativeFeatures = []string{}
			if !strings.EqualFold(v, "off") {
				meta.CreativeFeatures = strings.Split(v, ",")
			}
		}
		adsLauncher := adsmanager.NewWorker(entClient, keys, meta.NewClient("").WithSecret(meta.PlatformSecret(entClient, keys, os.Getenv("MF_META_APP_SECRET"))), logger)
		// Advantage+ creative and audience follow the plan and the business's choice (plan M2).
		adsLauncher.Gate = adtier.FromClient(subscriptions.NewClient(subscriptions.Config{ServiceURL: cfg.Subscriptions.URL, APIKey: cfg.Subscriptions.APIKey}))
		if adsLauncher.Gate != nil {
			adsLauncher.Gate.Exempt = adtier.ExemptTenants(entClient, cfg.PlatformTenant)
		}
		// The interests a new or running Meta ad's audience starts from (owner, 2026-12-28).
		adInterests := &adinterests.Finder{DB: entClient, Meta: adsLauncher.Meta, Logger: logger.Named("ads-interests"),
			Writer: &fieldsuggest.Client{URL: cfg.API.MarketFlowAIURL, Key: cfg.API.InternalServiceKey}}
		adsLauncher.Interests = adInterests
		// The owner hears of an ad that could not be set up: on Meta it only looks paused.
		adsLauncher.OnFailed = worker.NewPublishFailureNotice(entClient, tokenNotif, cfg.API.PortalURL, logger).Launch
		jobs.Go("ads-launcher", adsLauncher.Run)
		// These take the once-per-period claim as an argument.
		perPeriod := func(run func(context.Context, func(context.Context, string, time.Duration) bool)) func(context.Context) {
			return func(ctx context.Context) { run(ctx, sharedcache.ClaimPeriod) }
		}
		// Backup to the leadgen webhook: live lead boosts' forms are read every 15 minutes (decision 279).
		jobs.Go("lead-poll", perPeriod(adsmanager.NewLeadPoll(adsLauncher, leads.NewService(entClient, logger)).Run))
		// Every connected Page gets the leadgen, feed and messages webhooks, boost or not (Phase 8).
		jobs.Go("page-subscriptions", perPeriod(worker.NewPageSubscriptions(entClient, keys, adsLauncher.Meta, logger).Run))
		// YouTube comments on connected channels come into the inbox every 30 minutes (Phase 8).
		jobs.Go("youtube-comments", perPeriod(worker.NewYouTubeComments(entClient, keys, logger).Run))
		// TikTok comments on connected business accounts, every 15 minutes, once TikTok grants the
		// Accounts API (Phase 8 step 7); with no tiktok_business account it reads nothing.
		jobs.Go("tiktok-comments", perPeriod(worker.NewTikTokComments(entClient, keys, logger).Run))

		// Ad autopilots (Sprint 20): each agent's week by email, on Mondays.
		jobs.Go("autopilot-weekly", worker.NewAutopilotWeekly(entClient, tokenNotif, cfg.API.PortalURL, logger).Run)
		// Every business's week by email, on Mondays (Sprint 7 #52), unless the owner turned it off.
		jobs.Go("weekly-report", worker.NewWeeklyReport(entClient, tokenNotif, cfg.API.PortalURL, logger).
			// The week on WhatsApp too, to assistant users inside their window (Sprint 17); the
			// mf_weekly_summary template waits for a source of the week's AI credits.
			WithWhatsApp(rdb, creative.NewPlatformWhatsApp(entClient, tokenNotif, cfg.PlatformTenant, "marketflow-worker").
				WithRich(rdb, waRichCfg).WithTemplates(waTplCfg, logger)).
			// The Google Ads part: applied, waiting (with WhatsApp approval codes), score trend.
			WithAds(func(ctx context.Context, tenantID uuid.UUID, from, to time.Time) (adsetup.AdsWeek, error) {
				return adsetup.WeekSummary(ctx, entClient, tenantID, from, to)
			}).
			Run)

		// Competitor ad intel (Sprint 24): each tenant's competitors scanned once a week.
		jobs.Go("competitor-scan", worker.NewCompetitorScan(entClient, cfg.API.MarketFlowAIURL, cfg.API.InternalServiceKey, logger).
			WithChangeHook(func(ctx context.Context, tenantID uuid.UUID) { todayprompts.Invalidate(ctx, rdb, tenantID) }).Run)
		// The auto-optimiser (owner, 2026-11-30): each Google Ads account's free fixes once per
		// ads.auto_optimise.interval (cross-replica claim, backoff, logged with Undo).
		autoSetup := &adsetup.Handler{DB: entClient, Keys: keys,
			Tokens: google.NewTokensFor(entClient, keys, google.ProviderGoogleAds, google.ProviderGoogleAdsName),
			HTTP:   &http.Client{Timeout: 30 * time.Second}, Web: publicweb.Client(8*time.Second, 3), Logger: logger.Named("ads-setup"),
			Fetch: publicweb.Client(30*time.Second, 3),
			// The same parts as the API's handler. Until 2026-12-28 these four were missing here, so
			// no Meta ad set was ever fixed on its own, and Google campaigns got no pictures, no
			// logos and no pages from the business's own website.
			Meta: meta.NewClient("").WithSecret(metaSecret), TikTok: tiktok.NewClient(),
			Links: renderLinks.Links, Facts: placeFacts.BusinessFacts,
			Inherited: creative.InheritedPictures(entClient, cfg.API.PortalURL),
			// A budget raise approved by WhatsApp is held at the Run ads cap in the account's currency.
			Currency: func(ctx context.Context, tenantID uuid.UUID) string {
				return tenant.CurrencyOf(ctx, entClient, tenantID, tenant.PlatformCurrency)
			},
			KESPer: fxrate.New(cfg.TreasuryURL, cfg.CrossServiceKey, cfg.PlatformTenant, sharedcache.New(rdb, logger)).KESPer,
			// Google's budget raises approved by WhatsApp pass the same whole-campaign cap rule.
			RaiseCheck: adcampaigns.RaiseCheckFor(budgetSvc), Interests: adInterests, Lock: adsetup.RedisLock(rdb)}
		// Ad optimisations by plan; Google-made pictures go into Brand images within the plan's
		// kept-file limits (plan M2, M3).
		adSubs := subscriptions.NewClient(subscriptions.Config{ServiceURL: cfg.Subscriptions.URL, APIKey: cfg.Subscriptions.APIKey})
		autoSetup.Gate = adtier.FromClient(adSubs)
		if autoSetup.Gate != nil {
			autoSetup.Gate.Exempt = adtier.ExemptTenants(entClient, cfg.PlatformTenant)
		}
		autoSetup.Images = brandimages.NewService(entClient, mediaStore, brandImagesCfg, logger).WithFaceEnded(purger.EndFace).
			WithGuard(&library.Guard{DB: entClient, Ents: library.EntsOf(adSubs), Incr: library.RedisIncr(rdb), BrandImages: brandimages.Usage})
		autoSetup.Auto = adsetup.NewAutoOptimiser(autoSetup, cfg.API.MarketFlowAIURL, cfg.API.InternalServiceKey, cfg.API.PortalURL)
		autoSetup.Auto.PanelCopy = creative.NewRenderer(entClient, cfg.API.MarketFlowAIURL, cfg.API.InternalServiceKey, logger).
			WithBrandImages(renderLinks).WithFacts(placeFacts.BusinessFacts, crawlerReader).WithCardLink(postKit).PanelCopy
		autoRef.Store(autoSetup) // WhatsApp approvals go through it from now on
		jobs.Go("ads-auto-optimiser", autoSetup.Auto.Run)
		// The free set-up fixes of every connected ad account, straight after it is connected and once
		// a day (owner, 2026-12-30).
		autoSetup.OnLifted = worker.NewPublishFailureNotice(entClient, tokenNotif, cfg.API.PortalURL, logger).Lifted
		jobs.Go("ads-auto-setup", autoSetup.RunSetup)

		// Meta Graph API: a weekly check that emails the platform owner when a newer version than
		// meta.GraphVersion is released (owner, 2026-11-10; the upgrade itself stays a reviewed change).
		jobs.Go("graph-version-watch", worker.NewGraphVersionWatch(entClient, tokenNotif, cfg.PlatformTenant, sharedcache.ClaimOnce, logger).Run)
		// Media storage (Sprint 14): per-tenant R2 lifecycle backstop on drafts and temporary
		// renders (needs MF_MEDIA_R2_ACCOUNT_ID and MF_MEDIA_R2_LIFECYCLE_TOKEN), and a daily alert
		// through the platform alert path while live bytes are above MF_MEDIA_LIVE_BYTES_ALERT.
		storageCfg := objectstore.FromEnv()
		jobs.Go("media-lifecycle", worker.NewMediaLifecycle(cfg.MediaStorage, storageCfg.PublicBucket, storageCfg.PrivateBucket,
			worker.EntMediaUsage{DB: entClient},
			worker.NewPlatformAlert(entClient, tokenNotif, cfg.AuthServiceURL, cfg.CrossServiceKey, cfg.PlatformTenant, logger),
			sharedcache.ClaimOnce, logger).Run)

		// AI provider models (owner, 2026-11-11): a daily listing of each provider's models; a new
		// version in a watched family alerts platform admins on Slack (auth-api) and by email.
		jobs.Go("model-watch", worker.NewModelWatch(entClient, keys, rdb, tokenNotif, cfg.AuthServiceURL, cfg.CrossServiceKey,
			cfg.PlatformTenant, sharedcache.ClaimOnce, logger).Run)

		// Sprint 15: models the providers retire (platform service_config models.shutdown_dates) are
		// warned 30 and 7 days ahead, once each, to the platform owner.
		jobs.Go("model-shutdown-watch", worker.NewShutdownWatch(entClient, sharedcache.ClaimOnce,
			worker.NewPlatformAlert(entClient, tokenNotif, cfg.AuthServiceURL, cfg.CrossServiceKey, cfg.PlatformTenant, logger),
			logger).Run)

		// Sprint 15: last month's cost and margin report, once a month, to the platform owner (Slack
		// and email), flagging what is under the margin floor. Priced at the registry's rate.
		jobs.Go("monthly-cost-report", worker.NewMonthlyCostReport(
			admin.NewCostReportHandler(entClient, rawDB, nil, logger).WithPlatformSlug(cfg.PlatformTenant),
			sharedcache.ClaimOnce,
			worker.NewPlatformAlert(entClient, tokenNotif, cfg.AuthServiceURL, cfg.CrossServiceKey, cfg.PlatformTenant, logger),
			logger).Run)

		// Search Console (growth plan Phase 6): once a day, the platform sitemap is submitted and
		// every connected property's search terms land on their tenants.
		jobs.Go("search-console", worker.NewSearchConsoleDaily(entClient, keys, sharedcache.ClaimOnce, cfg.API.PortalURL, logger).Run)
		// Google reviews (Phase 6): read daily through the tenant's Business Profile connection (the
		// fallback behind the push), drafted by Vera, 4 and 5 stars sent when the plan and the
		// tenant allow, 1 to 3 stars a follow-up for a person.
		seoSubs := subscriptions.NewClient(subscriptions.Config{ServiceURL: cfg.Subscriptions.URL, APIKey: cfg.Subscriptions.APIKey})
		jobs.Go("gbp-reviews", worker.NewGBPReviewsDaily(entClient, keys, cfg, seoSubs.ConsumerHasFeature, sharedcache.ClaimOnce, logger).Run)
		// IndexNow: new or changed /p/ and /f/ pages, once a day per URL (key: seo.indexnow_key).
		jobs.Go("indexnow", worker.NewIndexNowDaily(entClient, sharedcache.ClaimOnce, cfg.API.PortalURL, logger).Run)
		// Today's prices of the Forever stores in use, for the chat's answers (owner, 2026-12-31).
		jobs.Go("shop-prices", perPeriod(worker.NewShopPrices(entClient, logger).Run))

		// Endpoint discovery (Sprint 25, decision 61): each service's OpenAPI spec read once a week;
		// new marketing-safe read routes wait for the platform owner's approval.
		if services, err := endpoints.ServicesFromConfig(cfg.EndpointScan.Services); err != nil {
			logger.Error("endpoint scan disabled: MF_ENDPOINT_SCAN_SERVICES is not valid JSON", zap.Error(err))
		} else {
			scanner := endpoints.NewScanner(endpoints.EntStore{DB: entClient}, services, cfg.EndpointScan.Key(cfg.CrossServiceKey), logger)
			jobs.Go("endpoint-scan", func(ctx context.Context) { scanner.RunWeekly(ctx, sharedcache.ClaimOnce) })
		}

		// Knowledge base (Sprint 25): embeds waiting entries each minute, and walks each MarketFlow
		// tenant's catalogue once a day for real prices, deletions and newly active tenants.
		jobs.Go("kb-embed", worker.NewKBEmbedSweep(entClient, worker.NewEmbeddingHandler(cfg, entClient, rawDB, logger), logger).Run)
		jobs.Go("kb-source-sync", worker.NewKBSourceSweep(entClient, knowledge.NewSync(entClient, rawDB),
			creative.NewOfferings(cfg.API.InventoryURL, cfg.API.InternalServiceKey, logger).
				WithSource(onboarding.WebsiteOfferings(entClient, onboarding.NewWebsiteCatalog(cfg.API.WebsiteURL, nil), cfg.PlatformTenant)),
			logger).Run)

		// Social inbox (Sprint 22): tags new comments and DMs with a buyer intent.
		inboxGraph := inbox.NewGraph(meta.GraphURL).WithProof(metaSecret)
		jobs.Go("inbox-tagger", worker.NewInboxTagger(entClient, cfg.API.MarketFlowAIURL, cfg.API.InternalServiceKey, logger).
			WithAutoReply(keys, inboxGraph).
			// Vera answers Messenger and Instagram DMs and logs leads from them (Phase 8).
			WithVera(keys, inboxGraph, leads.NewService(entClient, logger),
				// The plan gate: AI chat agent on the tenant's plan (the platform owner always passes).
				subscriptions.NewClient(subscriptions.Config{ServiceURL: cfg.Subscriptions.URL, APIKey: cfg.Subscriptions.APIKey}).ConsumerHasFeature).Run)

		pubWorker := publishing.NewWorker(pubStore, pubRunner, logger)
		pubNotice := worker.NewPublishFailureNotice(entClient, tokenNotif, cfg.API.PortalURL, logger)
		pubWorker.OnFailed = pubNotice.Notify
		// Owner 2026-11-10: an approved video is removed 48 hours after it is used; the client is
		// emailed the link first (afterUse is built with the autopilot pipeline above).
		// Approve and post from WhatsApp (Sprint 17): the requester hears once every post is done.
		pubResult := worker.NewWhatsAppPublishResult(entClient, rdb,
			creative.NewPlatformWhatsApp(entClient, tokenNotif, cfg.PlatformTenant, "marketflow-worker").
				WithRich(rdb, waRichCfg).WithTemplates(waTplCfg, logger), cfg.API.PortalURL, logger)
		pubWorker.OnDone = func(ctx context.Context, j *publishing.Job) {
			afterUse.CheckJob(ctx, j.ID)
			pubResult.Check(ctx, j.ID)
		}
		// A TikTok video that waits in the person's inbox: they hear at once what to tap.
		pubWorker.OnWaiting = func(ctx context.Context, j *publishing.Job) {
			pubNotice.Waiting(ctx, j)
			pubResult.Check(ctx, j.ID)
		}
		jobs.Go("publishing", pubWorker.Run)
	}

	// Health endpoint
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", worker.HealthHandler(worker.HealthSources{
		NATS: nc.Status, Consumers: reg.Health, Jobs: jobs.Status, StartedAt: startedAt,
	}))
	srv := &http.Server{
		Addr:              fmt.Sprintf(":%d", cfg.HTTP.Port),
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}
	go func() {
		logger.Info("worker health server listening", zap.String("addr", srv.Addr))
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			logger.Error("health server", zap.Error(err))
		}
	}()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	<-sigCh
	logger.Info("shutdown signal received")

	// The order matters, and it all fits in the pod's 60 second grace period: no new messages and the
	// ones in hand finish, then the loops stop, then what they published is sent, then the pool closes.
	if busy := reg.Drain(35 * time.Second); len(busy) > 0 {
		logger.Warn("consumers cut off at shutdown; their messages come again", zap.Strings("durables", busy))
	}
	cancel()
	if left := jobs.Wait(12 * time.Second); len(left) > 0 {
		logger.Warn("background jobs cut off at shutdown", zap.Strings("jobs", left))
	}
	if err := nc.FlushTimeout(3 * time.Second); err != nil {
		logger.Warn("NATS flush at shutdown", zap.Error(err))
	}
	nc.Close()
	shutCtx, shutCancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer shutCancel()
	_ = srv.Shutdown(shutCtx)
}
