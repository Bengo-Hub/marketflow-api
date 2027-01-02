package main

import (
	"context"
	"database/sql"
	"log"
	"os"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/campaign"
	"github.com/bengobox/marketflow-api/internal/ent/nurturesequence"
	"github.com/bengobox/marketflow-api/internal/ent/serviceconfig"
	"github.com/bengobox/marketflow-api/internal/flp"
	"github.com/bengobox/marketflow-api/internal/modules/adinterests"
	"github.com/bengobox/marketflow-api/internal/modules/adsetup"
	"github.com/bengobox/marketflow-api/internal/modules/googleads"
	"github.com/bengobox/marketflow-api/internal/modules/knowledge"
	"github.com/bengobox/marketflow-api/internal/modules/leads"
	"github.com/bengobox/marketflow-api/internal/modules/marketingos"
	"github.com/bengobox/marketflow-api/internal/platform/adbudget"
	"github.com/bengobox/marketflow-api/internal/platform/adconversions"
	"github.com/bengobox/marketflow-api/internal/platform/leadresponse"
	"github.com/bengobox/marketflow-api/internal/platform/runads"
	"github.com/google/uuid"
	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/joho/godotenv"
	"go.uber.org/zap"
)

func main() {
	_ = godotenv.Load()

	// Prefer the direct PostgreSQL URL (POSTGRES_MIGRATE_URL) to bypass PgBouncer for seed DDL/DML.
	dbURL := os.Getenv("POSTGRES_MIGRATE_URL")
	if dbURL == "" {
		dbURL = os.Getenv("POSTGRES_URL")
	}
	if dbURL == "" {
		log.Fatal("POSTGRES_URL is required")
	}

	// SEED_SCOPE controls KB visibility:
	//   "platform" (default) — shared across every tenant, consumed by the RAG
	//                          as the base knowledge corpus
	//   "tenant"             — tenant-private overrides / customisations
	scope := os.Getenv("SEED_SCOPE")
	if scope == "" {
		scope = "platform"
	}
	if scope != "platform" && scope != "tenant" {
		log.Fatalf("invalid SEED_SCOPE %q (use 'platform' or 'tenant')", scope)
	}

	// TENANT_ID: for platform scope we still need a real tenant row (FK
	// constraint) but it's purely a storage home — the platform-owner
	// tenant. For tenant scope the user must supply the target tenant UUID.
	tenantID := os.Getenv("TENANT_ID")
	if tenantID == "" && scope == "tenant" {
		log.Fatal("TENANT_ID is required when SEED_SCOPE=tenant")
	}
	var tid uuid.UUID
	if tenantID != "" {
		var err error
		tid, err = uuid.Parse(tenantID)
		if err != nil {
			log.Fatalf("invalid TENANT_ID: %v", err)
		}
	}

	db, err := sql.Open("pgx", dbURL)
	if err != nil {
		log.Fatalf("open db: %v", err)
	}
	db.SetMaxOpenConns(4)
	defer db.Close()

	ctx := context.Background()
	if err := db.PingContext(ctx); err != nil {
		log.Fatalf("ping db: %v", err)
	}

	drv := entsql.OpenDB(dialect.Postgres, db)
	client := ent.NewClient(ent.Driver(drv))
	defer client.Close()

	// Resolve the platform-owner tenant UUID for platform-scope rows (FK).
	if scope == "platform" && tid == uuid.Nil {
		ownerSlug := os.Getenv("PLATFORM_TENANT_SLUG")
		if ownerSlug == "" {
			ownerSlug = "codevertex"
		}
		var ownerID string
		if err := db.QueryRowContext(ctx,
			`SELECT id FROM tenants WHERE slug = $1 LIMIT 1`, ownerSlug,
		).Scan(&ownerID); err != nil {
			log.Fatalf("resolve platform tenant %q: %v (ensure auth-api seed has run and the tenant exists)", ownerSlug, err)
		}
		tid, err = uuid.Parse(ownerID)
		if err != nil {
			log.Fatalf("parse platform tenant id: %v", err)
		}
		log.Printf("Platform scope: anchoring rows to %s tenant (%s)", ownerSlug, tid)
	}

	log.Printf("Seeding scope=%s tenant=%s...", scope, tid)

	// Phase 1: RBAC — permissions, roles, role-permission mappings (Django-style)
	permsSeeded := seedPermissions(ctx, client)
	rolesSeeded := seedRoles(ctx, client, tid)
	mappingsSeeded := seedRolePermissionMappings(ctx, client, tid)
	log.Printf("RBAC: %d permissions, %d roles, %d mappings seeded", permsSeeded, rolesSeeded, mappingsSeeded)

	// Phase 2: Knowledge base seed sets (Codevertex platform, Kenya tax, FLP products, FAQ,
	// business opportunity and compliance), each brought in line with its file.
	kbSeeded := syncSeedSets(ctx, db, tid, scope)
	log.Printf("KB: %d seeded entries created or rewritten", kbSeeded)

	// Phase 3: Default nurture sequence templates (platform scope only).
	// Every tenant auto-enrols leads into these on lead.created; tenants can
	// clone them into tenant scope later when they want customisation.
	sequencesSeeded := seedNurtureSequences(ctx, client, tid, scope)
	log.Printf("Nurture: %d sequence templates seeded", sequencesSeeded)
	if scope == "platform" {
		log.Printf("Lead response: %d platform defaults seeded", seedLeadResponseDefaults(ctx, client))
		log.Printf("Run ads: %d platform defaults seeded", seedConfigDefaults(ctx, client, runAdsDefaults))
		log.Printf("Ads setup: %d platform defaults seeded", seedConfigDefaults(ctx, client, adsSetupDefaults))
		log.Printf("Lead deals: %d platform defaults seeded", seedConfigDefaults(ctx, client, leadDealDefaults))
		// Forever tenants follow the shared brand brief: drop the defaults onboarding once copied.
		fixLog, _ := zap.NewProduction()
		if n, err := marketingos.CleanForeverBrandCopies(ctx, client, fixLog); err != nil {
			log.Printf("Forever brand fixup stopped after %d tenants: %v", n, err)
		} else {
			log.Printf("Forever brand fixup: %d tenants cleaned", n)
		}
	}

	// Phase 4: Default campaign templates — starter lead-gen / recruitment /
	// retargeting blueprints tenants can clone and populate with their own
	// ad-account IDs + creative.
	campaignsSeeded := seedCampaignTemplates(ctx, client, tid, scope)
	if n := seedAgentTemplates(ctx, client, tid, scope); n > 0 {
		log.Printf("agent templates seeded: %d", n)
	}
	log.Printf("Campaigns: %d starter templates seeded", campaignsSeeded)
}

// syncSeedSets brings every knowledge base seed set (internal/modules/knowledge/seed_sets.go) in
// line with its file: new entries are created, changed ones rewritten and queued for
// re-embedding, removed ones retired, each set touching only its own rows. The sets keep the
// scope and tenant the old create-only seed wrote them in (SEED_SCOPE and the anchor tenant); the
// Codevertex set runs in platform scope only. Safe to run from several pods at once. Returns the
// entries created or rewritten.
func syncSeedSets(ctx context.Context, db *sql.DB, tenantID uuid.UUID, scope string) int {
	total := 0
	for _, set := range knowledge.SeedSets() {
		if set.PlatformOnly && scope != knowledge.ScopePlatform {
			continue
		}
		setScope, setTenant := scope, tenantID
		if set.TenantSlug != "" {
			// A tenant's own set always goes to that tenant, in tenant scope.
			id, ok := tenantIDBySlug(ctx, db, set.TenantSlug)
			if !ok {
				log.Printf("  %s KB skipped: tenant %q not found", set.Name, set.TenantSlug)
				continue
			}
			setScope, setTenant = knowledge.ScopeTenant, id
		}
		entries, err := set.Entries()
		if err != nil {
			log.Printf("Warning: %s KB not loaded: %v", set.Name, err)
			continue
		}
		res, err := knowledge.SyncSeedSet(ctx, db, set, setScope, setTenant, entries)
		if err != nil {
			log.Printf("Warning: %s KB sync stopped: %v", set.Name, err)
		}
		for _, s := range res.Skipped {
			log.Printf("Warning: %s KB entry %q left out: a hand-written %s entry has the same category and title", set.Name, s, scope)
		}
		log.Printf("  %s KB (%d in file): %d created, %d updated, %d unchanged, %d retired, %d skipped",
			set.Name, len(entries), res.Created, res.Updated, res.Unchanged, res.Retired, len(res.Skipped))
		total += res.Created + res.Updated
	}
	return total
}

// tenantIDBySlug reads a tenant's id by slug; false when there is no such tenant.
func tenantIDBySlug(ctx context.Context, db *sql.DB, slug string) (uuid.UUID, bool) {
	var id uuid.UUID
	if err := db.QueryRowContext(ctx, `SELECT id FROM tenants WHERE slug = $1`, slug).Scan(&id); err != nil {
		return uuid.Nil, false
	}
	return id, true
}

// ── Default nurture sequence templates ───────────────────────────────────
// Generic templates for every business plus five Forever (FBO) flows derived from
// docs/use-cases/fbo-workflows.md. Seeded with scope='platform' under the anchor tenant; leads
// are never auto-enrolled into platform templates. The Forever flows carry BusinessType "flp"
// and are created only when the anchor tenant is a Forever tenant.
// Idempotent — dedupe on (scope='platform', name).

type seqStep struct {
	DelayHours int    `json:"delay_hours"`
	Channel    string `json:"channel"` // email | whatsapp | sms
	Template   string `json:"template,omitempty"`
	Subject    string `json:"subject,omitempty"`
	Body       string `json:"body,omitempty"`
	Branch     string `json:"branch,omitempty"` // optional next-sequence slug
	// Optional: a step that cannot reach the lead on its channel (no address, no WhatsApp consent,
	// a send the provider refuses) is skipped instead of moving to another channel or stopping.
	Optional bool `json:"optional,omitempty"`
	// WATemplate, WAParams and WAButton send a WhatsApp step as an approved Meta template from the
	// tenant's own number: WAParams name the variables for {{1}}..{{n}}, WAButton is the URL
	// button's suffix (variables allowed).
	WATemplate string   `json:"wa_template,omitempty"`
	WAParams   []string `json:"wa_params,omitempty"`
	WAButton   string   `json:"wa_button,omitempty"`
}

// stepMaps turns template steps into the stored JSON form.
func stepMaps(in []seqStep) []map[string]any {
	steps := make([]map[string]any, 0, len(in))
	for _, st := range in {
		m := map[string]any{
			"delay_hours": st.DelayHours,
			"channel":     st.Channel,
			"template":    st.Template,
			"subject":     st.Subject,
			"body":        st.Body,
			"branch":      st.Branch,
		}
		if st.Optional {
			m["optional"] = true
		}
		if st.WATemplate != "" {
			m["wa_template"] = st.WATemplate
			params := make([]any, len(st.WAParams))
			for i, p := range st.WAParams {
				params[i] = p
			}
			m["wa_params"] = params
			m["wa_button"] = st.WAButton
		}
		steps = append(steps, m)
	}
	return steps
}

// instantFollowUpVersion is the version of the "Instant follow-up" steps below. The seed rewrites
// the stored platform template when its metadata.steps_version is older, once, so every tenant
// that inherits it (leadresponse.FollowUpFor) sends the current wording. Bump it with each
// change to those steps.
const instantFollowUpVersion = 3

type seqDef struct {
	Name           string
	TriggerEvent   string
	LeadTypeFilter string
	Description    string
	Steps          []seqStep
	// BusinessType "flp" marks a Forever template. It is never created under a non-FLP anchor
	// tenant (the platform tenant is not FLP), so generic tenants only get the generic defaults.
	BusinessType string
}

func defaultSequences() []seqDef {
	return []seqDef{
		{
			// Owner 2026-11-24: ask won customers for a testimonial. Opt-in like every template:
			// a tenant copies it in Nurture; the worker (ConvertedEnrol) enrols leads marked
			// converted in the last 30 days, and the delay counts from the sale.
			Name:         "Ask for a testimonial",
			TriggerEvent: "lead.converted",
			Description:  "A week after a lead becomes a customer, ask them to share their experience on your testimonial page.",
			Steps: []seqStep{
				{DelayHours: 168, Channel: "email",
					Subject: "How was your experience with {{fbo_name}}?",
					Body: "Hi {{first_name}}, thank you for choosing {{fbo_name}}. If you have a minute, we would love to hear how it went: " +
						"<a href=\"{{testimonial_link}}\">share your experience</a>. We read every word, and nothing is shown publicly without your consent."},
			},
		},
		{
			// Owner 2026-11-24: on by default for every tenant (opt-out in Settings, Lead
			// response). Every tenant inherits it (leadresponse.FollowUpFor), never a copy, and the
			// words come from the tenant's own name and links. The follow-up stops as soon as the
			// lead replies, books a meeting or the team contacts them. Honest wording only: no
			// invented deadlines or scarcity. Every step is optional: one the lead cannot receive
			// is skipped. WhatsApp goes only with the lead's consent tick, from the tenant's own
			// number, as the mf_lead_hello_v1_btn template once Meta approved it.
			Name:         "Instant follow-up",
			TriggerEvent: "lead.created",
			Description:  "Thank every new lead within a minute with a link to book a call, then follow up after a day and after three days unless they reply, book or your team contacts them.",
			Steps: []seqStep{
				{DelayHours: 0, Channel: "email", Optional: true,
					Subject: "Thank you for contacting {{fbo_name}}",
					Body: "Hi {{first_name}},\n\nThank you for getting in touch with {{fbo_name}}. We have your message and a member of our team will reply to you.\n\n" +
						"If a call suits you, you can pick a time here: {{booking_link}}"},
				{DelayHours: 0, Channel: "whatsapp", Optional: true,
					WATemplate: "mf_lead_hello_v1_btn", WAParams: []string{"first_name", "fbo_name"}, WAButton: "book/{{tenant_slug}}",
					Body: "Hi {{first_name}}, thank you for your enquiry to {{fbo_name}}. We have received it and a member of our team will contact you. You can also pick a time for a call with the button below."},
				{DelayHours: 24, Channel: "whatsapp", Optional: true,
					WATemplate: "mf_lead_followup_v1_btn", WAParams: []string{"first_name", "fbo_name"}, WAButton: "book/{{tenant_slug}}",
					Body: "Hi {{first_name}}, your enquiry to {{fbo_name}} is still open with our team. Reply to this message if you have anything to add, or pick a time for a call with the button below."},
				{DelayHours: 0, Channel: "email", Optional: true,
					Subject: "Following up on your enquiry to {{fbo_name}}",
					Body: "Hi {{first_name}},\n\nI am following up on the enquiry you sent to {{fbo_name}} yesterday. We would be glad to help.\n\n" +
						"If it is easier to talk it through, choose a time that suits you: {{booking_link}}"},
				{DelayHours: 48, Channel: "email", Optional: true,
					Subject: "Your enquiry to {{fbo_name}}",
					Body: "Hi {{first_name}},\n\nThis is a last note about your enquiry to {{fbo_name}}. We are still happy to help whenever it suits you, and you can book a call at a time that works for you: {{booking_link}}\n\n" +
						"If you no longer need this, there is nothing to do; we will not follow up again."},
			},
		},
		{
			Name:         "Welcome",
			BusinessType: flp.BusinessType,
			TriggerEvent: "lead.created",
			Description:  "Convert new leads into first-order customers within 10 days.",
			Steps: []seqStep{
				{DelayHours: 0, Channel: "whatsapp",
					Body: "Hi {{first_name}}, I'm {{fbo_name}} — thanks for reaching out about Forever products! Happy to answer any questions."},
				{DelayHours: 24, Channel: "email",
					Subject: "5 aloe vera tips to get you started",
					Body:    "Welcome to the Forever family! Here are five starter tips for getting the most out of our aloe range.\n\nHave questions? <a href=\"{{whatsapp_link}}\">Chat with me on WhatsApp</a>."},
				{DelayHours: 72, Channel: "email",
					Subject: "Meet Clean 9 — our 9-day cleanse programme",
					Body:    "If you'd like to start with a focused wellness reset, C9 is the best-selling intro kit. Want me to send you the details?\n\n<a href=\"{{whatsapp_link}}\">Reply on WhatsApp</a> | <a href=\"{{shop_link}}\">Browse products</a>",
					Branch:  "C9 Offer"},
				{DelayHours: 168, Channel: "whatsapp",
					Body: "Any questions so far, {{first_name}}? I can jump on a 15-min call whenever works for you."},
			},
		},
		{
			Name:         "C9 Offer",
			BusinessType: flp.BusinessType,
			TriggerEvent: "lead.qualified",
			Description:  "Enrol lead in the 9-day Clean 9 educational drip + final purchase CTA on day 10.",
			Steps: []seqStep{
				{DelayHours: 0, Channel: "email",
					Subject: "What to expect from your 9 days",
					Body:    "C9 is a 9-day programme combining supplements, aloe gel and a meal plan. Here's your day-by-day schedule.\n\nQuestions? <a href=\"{{whatsapp_link}}\">Ask me on WhatsApp</a>."},
				{DelayHours: 48, Channel: "whatsapp",
					Body: "Day-2 check-in — how are you feeling? A lot of people notice better energy around day 3."},
				{DelayHours: 120, Channel: "email",
					Subject: "Your most common C9 questions answered",
					Body:    "Hunger, timings, recipes — the FAQ from 20,000+ Forever customers.\n\nStill have questions? <a href=\"{{whatsapp_link}}\">Chat with me on WhatsApp</a>."},
				{DelayHours: 192, Channel: "whatsapp",
					Body: "Open spots for the next C9 start date. Want me to reserve yours?"},
				{DelayHours: 240, Channel: "email",
					Subject: "Ready to start C9? Here's your link.",
					Body:    "Tap the button below to purchase with my distributor ID already applied.\n\n<a href=\"{{shop_link}}\">Order C9 now</a> | <a href=\"{{whatsapp_link}}\">Need help? WhatsApp me</a>"},
			},
		},
		{
			Name:           "Reorder",
			BusinessType:   flp.BusinessType,
			TriggerEvent:   "order.placed",
			LeadTypeFilter: "customer",
			Description:    "Lift reorder rate from ~18% to 35% by nudging consumables at day 25/28/35.",
			Steps: []seqStep{
				{DelayHours: 25 * 24, Channel: "whatsapp",
					Body: "Hey {{first_name}}, your aloe gel bottle should be running low — want me to drop a reorder link?"},
				{DelayHours: 28 * 24, Channel: "email",
					Subject: "Your basket is ready to go",
					Body:    "We've pre-filled a basket with your last order plus one complementary product. Ready when you are.\n\n<a href=\"{{shop_link}}\">Reorder now</a> | <a href=\"{{whatsapp_link}}\">Chat with me</a>"},
				{DelayHours: 35 * 24, Channel: "whatsapp",
					Body: "Final nudge — happy to schedule a 15-min wellness check-in if you'd like."},
			},
		},
		{
			Name:           "Recruitment",
			BusinessType:   flp.BusinessType,
			TriggerEvent:   "lead.qualified",
			LeadTypeFilter: "recruit",
			Description:    "Move curious leads toward an Opportunity Call + FBO signup.",
			Steps: []seqStep{
				{DelayHours: 0, Channel: "whatsapp",
					Body: "Hi {{first_name}} — happy you're curious about the business. Here's a short PDF that covers how it works."},
				{DelayHours: 24, Channel: "email",
					Subject: "3 common myths about building an FLP business",
					Body:    "Plus an income disclaimer and the honest numbers. Results vary — I'll share what I actually see from my team.\n\n<a href=\"{{whatsapp_link}}\">Ask me anything on WhatsApp</a> | <a href=\"{{recruit_link}}\">Join my team</a>"},
				{DelayHours: 72, Channel: "whatsapp",
					Body: "Want to join this week's Opportunity Call? 30 min, zero pressure."},
				{DelayHours: 168, Channel: "email",
					Subject: "The rank ladder, explained",
					Body:    "From Assistant Supervisor to Eagle Manager — the steps and the Forever2Drive incentive. Results vary; no income is guaranteed.\n\n<a href=\"{{recruit_link}}\">Start your journey</a> | <a href=\"{{whatsapp_link}}\">Questions? WhatsApp me</a>"},
				{DelayHours: 336, Channel: "whatsapp",
					Body: "Soft follow-up — any questions I can answer?"},
			},
		},
		{
			Name:         "Re-engagement",
			BusinessType: flp.BusinessType,
			TriggerEvent: "contact.dormant",
			Description:  "Reactivate 5-10% of 60-day dormant leads; clean the rest.",
			Steps: []seqStep{
				{DelayHours: 0, Channel: "email",
					Subject: "We miss you",
					Body:    "Here's what's new at Forever this quarter — products launched since we last spoke.\n\n<a href=\"{{shop_link}}\">See what's new</a> | <a href=\"{{whatsapp_link}}\">Chat with me</a>"},
				{DelayHours: 72, Channel: "whatsapp",
					Body: "Special starter offer — free product with your next purchase."},
				{DelayHours: 240, Channel: "email",
					Subject: "Should we keep sending?",
					Body:    "Update your preferences or unsubscribe in one click. We'll respect whichever you choose."},
			},
		},
		// ── Plan-requested baseline templates ────────────────────────────────
		{
			Name:           "Welcome Sequence",
			TriggerEvent:   "lead.created",
			LeadTypeFilter: "all",
			Description:    "Default welcome flow for all new leads.",
			Steps: []seqStep{
				{DelayHours: 0, Channel: "email",
					Subject: "Welcome to [Company Name]",
					Body:    "Hi {{lead_name}}, welcome! We're excited to have you. Let us know how we can help."},
				{DelayHours: 24, Channel: "email",
					Subject: "Here's how we can help you",
					Body:    "Here are some ways we can support your goals. Reply to this email or chat with us any time."},
			},
		},
		{
			Name:           "Product Tips",
			TriggerEvent:   "lead.created",
			LeadTypeFilter: "distributor",
			Description:    "Practical tips for distributor leads to grow their business.",
			Steps: []seqStep{
				{DelayHours: 48, Channel: "email",
					Subject: "Tips for your business",
					Body:    "Here are our top tips to get your business off to a strong start."},
				{DelayHours: 168, Channel: "email",
					Subject: "Advanced strategies",
					Body:    "Ready to take it further? These advanced strategies will help you scale."},
			},
		},
		{
			Name:           "Follow-up",
			TriggerEvent:   "lead.created",
			LeadTypeFilter: "pilot",
			Description:    "Follow-up sequence for pilot leads after initial inquiry.",
			Steps: []seqStep{
				{DelayHours: 24, Channel: "email",
					Subject: "Following up on your inquiry",
					Body:    "Hi {{lead_name}}, I wanted to follow up on your inquiry. Please let us know if you have any questions."},
			},
		},
		{
			Name:           "Reorder Reminder",
			TriggerEvent:   "lead.order_completed",
			LeadTypeFilter: "distributor",
			Description:    "Remind distributors to reorder at the 30-day mark.",
			Steps: []seqStep{
				{DelayHours: 720, Channel: "email",
					Subject: "Time to reorder?",
					Body:    "Hi {{lead_name}}, it's been about 30 days since your last order. Ready to restock?"},
			},
		},
	}
}

// ── Default campaign templates ───────────────────────────────────────────
// Starter campaigns per advertising platform. Scope='platform' means every
// tenant sees them in /{orgSlug}/campaigns as clonable blueprints. The
// listing endpoint already merges platform + tenant rows; tenants customise
// by cloning into scope='tenant'.

type campaignTemplate struct {
	Name         string
	Type         string // lead_gen | retargeting | recruitment | re_engagement
	Platform     string // meta | tiktok | google | linkedin | organic
	BudgetDaily  float64
	Currency     string
	AudienceMeta map[string]any
	Description  string
	// BusinessType "flp" marks a Forever template, created only under an FLP anchor tenant.
	BusinessType string
}

func defaultCampaignTemplates() []campaignTemplate {
	return []campaignTemplate{
		{
			Name:         "Meta Lead Ads — Starter",
			BusinessType: flp.BusinessType,
			Type:         "lead_gen",
			Platform:     "meta",
			BudgetDaily:  10.0,
			Currency:     "USD",
			Description:  "Facebook + Instagram lead-ads baseline. Clone, link a Page, attach a funnel, and go live.",
			AudienceMeta: map[string]any{
				"age_min": 25, "age_max": 55,
				"interests": []string{"wellness", "aloe vera", "direct sales"},
				"gender":    "all",
				"locations": []string{"KE", "UG", "TZ"},
			},
		},
		{
			Name:        "Meta Lead Ads, local business starter",
			Type:        "lead_gen",
			Platform:    "meta",
			BudgetDaily: 10.0,
			Currency:    "USD",
			Description: "Facebook and Instagram lead ads for any local business. Clone it, link a Page, attach a funnel and set your own audience.",
			AudienceMeta: map[string]any{
				"age_min": 18, "age_max": 65,
				"gender":    "all",
				"locations": []string{"KE"},
			},
		},
		{
			Name:         "Meta Retargeting — Website visitors (30d)",
			BusinessType: flp.BusinessType,
			Type:         "retargeting",
			Platform:     "meta",
			BudgetDaily:  5.0,
			Currency:     "USD",
			Description:  "Re-engage recent website or funnel visitors with the C9 offer.",
			AudienceMeta: map[string]any{
				"custom_audience": "website_visitors_30d",
				"exclude":         "purchased_last_60d",
			},
		},
		{
			Name:         "TikTok — Gen-Z wellness awareness",
			BusinessType: flp.BusinessType,
			Type:         "lead_gen",
			Platform:     "tiktok",
			BudgetDaily:  15.0,
			Currency:     "USD",
			Description:  "TikTok For Business prospecting — short-form video creative, autofill lead form.",
			AudienceMeta: map[string]any{
				"age_min":   18,
				"age_max":   34,
				"interests": []string{"fitness", "beauty", "side hustle"},
			},
		},
		{
			Name:         "Google Ads — Search (brand + category)",
			BusinessType: flp.BusinessType,
			Type:         "lead_gen",
			Platform:     "google",
			BudgetDaily:  20.0,
			Currency:     "USD",
			Description:  "Search campaign capturing intent on 'forever living', 'aloe vera gel', 'C9 cleanse'.",
			AudienceMeta: map[string]any{
				"keywords":       []string{"forever living kenya", "aloe vera gel", "clean 9 cleanse"},
				"match_type":     "phrase",
				"conversion_key": "lead_submit",
			},
		},
		{
			Name:        "Google Ads — Performance Max (retargeting)",
			Type:        "retargeting",
			Platform:    "google",
			BudgetDaily: 10.0,
			Currency:    "USD",
			Description: "PMax with customer-list + website audiences; leverages Google Ads Conversion Upload for closed-loop attribution.",
			AudienceMeta: map[string]any{
				"audience_types": []string{"customer_match", "website_visitors"},
			},
		},
		{
			Name:         "FBO Recruitment — LinkedIn sponsored",
			BusinessType: flp.BusinessType,
			Type:         "recruitment",
			Platform:     "linkedin",
			BudgetDaily:  15.0,
			Currency:     "USD",
			Description:  "Target network-marketing-curious professionals — 1:1 Opportunity Call CTA.",
			AudienceMeta: map[string]any{
				"job_titles": []string{"Sales Representative", "Entrepreneur", "Wellness Coach"},
				"seniority":  []string{"entry", "mid"},
			},
		},
		{
			Name:        "Organic — Re-engagement blast",
			Type:        "re_engagement",
			Platform:    "organic",
			BudgetDaily: 0,
			Currency:    "USD",
			Description: "Non-paid baseline: WhatsApp + email re-engagement for dormant leads (pairs with the daily dormancy cron).",
			AudienceMeta: map[string]any{
				"segment": "dormant_60d",
			},
		},
	}
}

// templateMeta is the metadata of a seeded platform template. A Forever template carries
// business_type "flp" so the lists show it to Forever tenants only.
func templateMeta(description, businessType string) map[string]any {
	m := map[string]any{"description": description, "platform_template": true}
	if businessType != "" {
		m[flp.MetaBusinessType] = businessType
	}
	return m
}

// seedsPlatformTemplate: a platform template is seeded for every business type it names, whatever
// the anchor tenant is. The anchor (codevertex) is not a Forever tenant, and the earlier check on
// it meant the Forever templates were never seeded (2026-12-02). business_type in the template's
// metadata already shows each one to the right tenants only.
func seedsPlatformTemplate(businessType string) bool {
	return businessType == "" || businessType == flp.BusinessType
}

func seedCampaignTemplates(ctx context.Context, client *ent.Client, tenantID uuid.UUID, scope string) int {
	if scope != "platform" {
		return 0
	}
	count := 0
	for _, t := range defaultCampaignTemplates() {
		if !seedsPlatformTemplate(t.BusinessType) {
			continue
		}
		exists, _ := client.Campaign.Query().
			Where(campaign.ScopeEQ("platform"), campaign.NameEQ(t.Name)).
			Exist(ctx)
		// A template is seeded once: one the owner deleted stays deleted on later deploys.
		marker := "seed.campaign_template." + t.Name
		if exists {
			markSeeded(ctx, client, marker) // seeded before markers existed
			continue
		}
		if seededOnce(ctx, client, marker) {
			continue
		}
		b := client.Campaign.Create().
			SetTenantID(tenantID).
			SetScope("platform").
			SetName(t.Name).
			SetCampaignType(t.Type).
			SetPlatform(t.Platform).
			SetStatus("draft").
			SetCurrency(t.Currency).
			SetMetadata(templateMeta(t.Description, t.BusinessType))
		if t.BudgetDaily > 0 {
			b.SetBudgetDaily(t.BudgetDaily)
		}
		if t.AudienceMeta != nil {
			b.SetTargetAudience(t.AudienceMeta)
		}
		if _, err := b.Save(ctx); err != nil {
			log.Printf("  failed to seed campaign template %q: %v", t.Name, err)
			continue
		}
		markSeeded(ctx, client, marker)
		count++
		log.Printf("  seeded campaign template: %s (%s)", t.Name, t.Platform)
	}
	return count
}

// seededOnce reports whether a platform seed marker exists (a service_configs row, platform level).
func seededOnce(ctx context.Context, client *ent.Client, key string) bool {
	ok, _ := client.ServiceConfig.Query().
		Where(serviceconfig.ConfigKey(key), serviceconfig.TenantIDIsNil()).Exist(ctx)
	return ok
}

// markSeeded records that a platform seed ran once, so a record the owner deletes is not
// created again on the next deploy.
func markSeeded(ctx context.Context, client *ent.Client, key string) {
	if seededOnce(ctx, client, key) {
		return
	}
	if err := client.ServiceConfig.Create().SetConfigKey(key).SetConfigValue("true").SetConfigType("bool").
		SetDescription("Seed marker: this record was seeded once; deleting it keeps it deleted.").Exec(ctx); err != nil {
		log.Printf("  seed marker %q not saved: %v", key, err)
	}
}

func seedNurtureSequences(ctx context.Context, client *ent.Client, tenantID uuid.UUID, scope string) int {
	// Platform templates only — tenant-scoped sequences should be created
	// from the /sequences UI, not the seed.
	if scope != "platform" {
		return 0
	}
	count := 0
	for _, s := range defaultSequences() {
		if !seedsPlatformTemplate(s.BusinessType) {
			continue
		}
		steps := stepMaps(s.Steps)
		meta := templateMeta(s.Description, s.BusinessType)
		isDefault := s.Name == "Instant follow-up" && s.TriggerEvent == leadresponse.TriggerLeadCreated
		if isDefault {
			meta[leadresponse.TemplateFlag] = true
			meta["steps_version"] = instantFollowUpVersion
		}
		existing, _ := client.NurtureSequence.Query().
			Where(
				nurturesequence.ScopeEQ("platform"),
				nurturesequence.NameEQ(s.Name),
			).First(ctx)
		if existing != nil {
			if isDefault {
				upgradeDefaultFollowUp(ctx, client, existing, steps, s.Description)
			}
			continue
		}
		builder := client.NurtureSequence.Create().
			SetTenantID(tenantID).
			SetScope("platform").
			SetName(s.Name).
			SetTriggerEvent(s.TriggerEvent).
			SetSteps(steps).
			SetActive(true).
			SetMetadata(meta)
		if s.LeadTypeFilter != "" {
			builder.SetLeadTypeFilter(s.LeadTypeFilter)
		}
		if _, err := builder.Save(ctx); err != nil {
			log.Printf("  failed to seed sequence %q: %v", s.Name, err)
			continue
		}
		count++
		log.Printf("  seeded sequence: %s (%d steps)", s.Name, len(s.Steps))
	}
	return count
}

// upgradeDefaultFollowUp brings the stored "Instant follow-up" platform template to the current
// steps once (metadata.steps_version older than instantFollowUpVersion) and marks it as the
// template every tenant gets a copy of. Tenant copies already made are never touched.
func upgradeDefaultFollowUp(ctx context.Context, client *ent.Client, row *ent.NurtureSequence, steps []map[string]any, description string) {
	v, _ := row.Metadata["steps_version"].(float64)
	if int(v) >= instantFollowUpVersion {
		return
	}
	meta := map[string]any{}
	for k, val := range row.Metadata {
		meta[k] = val
	}
	meta[leadresponse.TemplateFlag] = true
	meta["steps_version"] = instantFollowUpVersion
	meta["description"] = description
	if _, err := client.NurtureSequence.UpdateOne(row).SetSteps(steps).SetActive(true).SetMetadata(meta).Save(ctx); err != nil {
		log.Printf("  failed to upgrade %q: %v", row.Name, err)
		return
	}
	log.Printf("  upgraded sequence template: %s (steps v%d)", row.Name, instantFollowUpVersion)
}

// leadResponseDefaults are the platform defaults of lead response (owner, 2026-11-24), written to
// service_config only when missing, so a value a platform admin changed is kept.
var leadResponseDefaults = []struct{ key, value, typ, desc string }{
	{leadresponse.KeyFollowUp, "true", "bool", "Automatic follow-up to new leads by email and WhatsApp, for tenants that set nothing."},
	{leadresponse.KeyReminders, "15m,2h,24h", "string", "Reminders to the tenant's admins for a lead nobody contacted, in business time after it arrived."},
	{leadresponse.KeyBusinessDays, "1,2,3,4,5,6", "string", "Open days for lead reminders, 0 is Sunday."},
	{leadresponse.KeyBusinessHours, "08:00-18:00", "string", "Opening hours for lead reminders, in the tenant's time zone."},
	{leadresponse.KeyDailyList, "true", "bool", "The morning email lists every lead nobody contacted yet."},
	{leadresponse.KeyAlertWindow, "15m", "string", "Leads after the first in a burst wait this long and go out together in one team alert."},
}

// runAdsDefaults are the platform defaults of Run ads (owner, 2026-11-24, item 64), written only
// when missing. The rule of thumb is labelled as such wherever it is shown; its amounts are a
// starting point a platform admin tunes. TikTok's follow its published USD 20 a day per ad group
// and USD 30 best practice (read 2026-11-24); Meta's low tier follows a third-party figure of
// about USD 5 a day (not confirmed by Meta); Google's have no published basis.
var runAdsDefaults = []configDefault{
	{runads.KeyPlatforms, "meta,google,tiktok", "string", "Platforms switched on in a new Run ads plan."},
	{runads.KeyTier, "recommended", "string", "Budget tier a new Run ads plan picks: low, recommended or high."},
	{runads.KeyDays, "7", "int", "Days a new Run ads plan runs."},
	{"publishing.post_at_best_time", "off", "string", "Whether a post starts at each platform's best time (on) or now (off); tenants may choose their own."},
	{runads.KeyCurrency, runads.DefaultCurrency, "string", "Currency Run ads plans are shown in; tenants may choose their own. Each ad platform is sent its account's own currency."},
	{runads.KeyTotalCapKES, "0", "int", "Default total spend cap of a Run ads plan in KES (0 for none); tenants set their own."},
	{runads.KeyRuleOfThumbKES,
		`{"meta":{"low":650,"recommended":1300,"high":2600},"google":{"low":1000,"recommended":2000,"high":4000},"tiktok":{"low":2600,"recommended":3900,"high":6500}}`,
		"json", "Daily budgets in KES per platform and tier, shown as MarketFlow's rule of thumb when the platform gives no estimate."},
	{runads.KeyTikTokMinDailyUSD, "20", "int", "TikTok's minimum daily budget per ad group in USD (TikTok Ads help, About budget, read 2026-11-24)."},
	// The shared budget check (adbudget, owner 2026-11-29): each platform's lowest daily budget in
	// USD, converted to the plan's currency; create and launch refuse a plan under it.
	{adbudget.Key(adbudget.Google), "10", "float", "Lowest daily budget for Google Ads in USD. Google publishes no floor; this is MarketFlow's (owner 2026-11-29) so a Performance Max campaign can gather data."},
	// Floors in any currency ("<amount> <currency>"): the check uses the highest of the floor, the USD
	// minimum and the ad account's own live minimum (owner 2026-11-29: never under KES 300 a day).
	{adbudget.FloorKey(adbudget.Meta), "300 KES", "string", "Lowest daily budget for Meta in any currency, e.g. 300 KES. The ad account's own live minimum wins when it is higher."},
	{adbudget.FloorKey(adbudget.TikTok), "300 KES", "string", "Lowest daily budget for TikTok in any currency, e.g. 300 KES. TikTok's own USD 20 an ad group still applies when it is higher."},
	{adbudget.Key(adbudget.Meta), "1", "float", "Lowest daily budget for Meta in USD (impressions billing). The ad account's own minimum is checked as well."},
	{adbudget.Key(adbudget.TikTok), "20", "float", "Lowest daily budget for TikTok in USD, per ad group (TikTok Ads help, About budgets, read 2026-11-29). A campaign level budget needs USD 50."},
	{runads.KeyTikTokMode, "guided", "string", "TikTok in Run ads: guided (prefilled links) until TikTok approves the Marketing API app, then api."},
	{runads.KeyTikTokLinks, `{"home":"https://ads.tiktok.com/i18n/home?aadvid={advertiser_id}","campaign":"https://ads.tiktok.com/i18n/perf/campaign?aadvid={advertiser_id}","payment":"https://ads.tiktok.com/i18n/account/payment?aadvid={advertiser_id}","signup":"https://ads.tiktok.com/"}`,
		"json", "TikTok Ads Manager pages for the guided steps; {advertiser_id} is filled in."},
	// TikTok before and after its approvals (owner 2026-12-01). Until TikTok audits the app, posts go
	// to the person's TikTok inbox and Run ads is guided. Keys mirror publishing.KeyTikTokAudited, KeyTikTokDefaultPrivacy and
	// adsmanager.KeyTikTokSmartCreative, KeyTikTokLocations (literals keep the seed light).
	{"publishing.tiktok.audited", "false", "bool", "What TikTok last answered: false after it refused a public post as unaudited, true after it took one. MarketFlow sets it. While false, a refused video goes to the Inbox of the person's TikTok app."},
	{"publishing.tiktok.default_privacy", "SELF_ONLY", "string", "Privacy of a TikTok post made without the person's choices (the autopilot): PUBLIC_TO_EVERYONE, MUTUAL_FOLLOW_FRIENDS, FOLLOWER_OF_CREATOR or SELF_ONLY."},
	{"ads.tiktok.smart_creative", "on", "string", "TikTok Run ads in api mode: on makes the new ad group's ad a Smart Creative ad (TikTok mixes the ad's texts and calls to action), off one ad. Tenants may set their own; the plan can switch it."},
	{"ads.tiktok.location_ids", `{"KE":"192950","UG":"226074","TZ":"149590","RW":"49518","ET":"337996","NG":"2328926","GH":"2300660","ZA":"953987","US":"6252001","GB":"2635167"}`,
		"json", "TikTok location id per country for Run ads ad groups (GeoNames ids, as TikTok's /tool/region/ lists them)."},
	// Google-generated assets, cross-sharing and tiers (plan M2, M3; adsetup auto_assets.go,
	// adsmanager store.go and runads_google.go, platform/library). Tenants may set their own rows.
	{"ads.google_images.share", "approve", "string", "Pictures Google makes for a business's campaigns: approve (the owner taps Approve before they go into Brand images) or auto (copied on their own). Tenants choose in Settings, Ads setup."},
	{"ads.auto_optimise.search_themes", "on", "string", "The auto-optimiser fills each running Performance Max asset group towards Google's 50 search themes in the words buyers search (vocabulary, the field writer per offering, Keyword Planner volumes) and takes out ones it added that no longer fit (on or off)."},
	// The compliance gate (platform/compliance, owner 2026-12-26). New content only: an ad made
	// before gate_from is approved as before. The keys mirror compliance.KeyGate, KeyFrom and
	// KeyBlocked (literals keep the seed light).
	{"compliance.gate", "on", "string", "Reads every ad, caption, boost, bulk message, sequence and lead page before it goes out: banned claims and breaches of the rules stop it, a doubt needs an owner's reason (on or off)."},
	{"compliance.gate_from", "2026-12-29T17:30:00Z", "string", "Ads made before this time are approved without the check (RFC 3339 time)."},
	{"compliance.blocked_categories", "tobacco,drugs,weapons", "string", "Restricted categories nobody may advertise, in one comma separated list. The others are allowed with their own rules."},
	// Daily follow-up tasks for quiet leads and deals (internal/worker/crm_followups.go).
	{"crm.follow_ups", "on", "string", "Every morning, make a task for each open deal and open lead nobody has touched for some days (on or off). It goes to the record's owner; nothing is sent to the customer."},
	{"crm.follow_ups.lead_days", "7", "int", "Days without any activity before an open lead gets a follow-up task (1 to 90)."},
	{"crm.follow_ups.deal_days", "14", "int", "Days without any activity before an open deal gets a follow-up task (1 to 90)."},
	{"crm.follow_ups.max_per_day", "10", "int", "Most follow-up tasks a business gets in one day, deals first and then the leads with the highest score (1 to 100)."},
	{"crm.follow_ups.messages", "on", "string", "The Sales Rep writes a ready message on each follow-up task, for a person to read, change and send (on or off)."},
	// A lead who buys becomes a customer (leads.KeyConvertOnSale and KeySaleWindow).
	{"leads.convert_on_sale", "on", "string", "Marks a lead converted when the same person buys at the till or in the online shop, pays, or their deal is won. Their follow-ups end and the ad accounts hear of the sale (on or off)."},
	{"leads.convert_on_sale_window", "2160h", "string", "How old a lead may be for a sale to count as its result (24h to 8760h)."},
	// Lead scoring rules every tenant inherits until it saves its own (leadscoring.Key, owner
	// 2026-12-02). A booked call from an ad with both contact details reaches 70, the qualified mark.
	{"leads.scoring.rules", `{"rules":[` +
		`{"name":"Booked a call","conditions":{"field":"source","op":"eq","value":"booking"},"score_delta":35,"sort_order":0},` +
		`{"name":"Qualified by the team","conditions":{"field":"status","op":"eq","value":"qualified"},"score_delta":20,"sort_order":1},` +
		`{"name":"Gave a phone number","conditions":{"field":"phone","op":"exists"},"score_delta":15,"sort_order":2},` +
		`{"name":"Gave an email","conditions":{"field":"email","op":"exists"},"score_delta":10,"sort_order":3},` +
		`{"name":"Said what they need","conditions":{"field":"interest","op":"exists"},"score_delta":10,"sort_order":4},` +
		`{"name":"Came from a Google ad click","conditions":{"field":"gclid","op":"exists"},"score_delta":10,"sort_order":5},` +
		`{"name":"Came from a paid ad","conditions":{"field":"utm_medium","op":"in","value":["cpc","ppc","paid","paid_social","paidsocial"]},"score_delta":10,"sort_order":6},` +
		// The conversation moving on raises the score (owner, 2026-12-08).
		`{"name":"Replied to a follow-up","conditions":{"field":"replies","op":"gte","value":1},"score_delta":10,"sort_order":7},` +
		`{"name":"Kept the conversation going","conditions":{"field":"replies","op":"gte","value":3},"score_delta":10,"sort_order":8},` +
		`{"name":"Asked for a person or named a big budget","conditions":{"field":"handoff_reason","op":"in","value":["asked for a person","budget at or above the hand-off value"]},"score_delta":20,"sort_order":9}]}`,
		"json", "Lead scoring rules every business uses until it saves its own in Settings, Lead scoring: {\"rules\":[{name, conditions {field, op, value}, score_delta, sort_order}]}. Scores are 0 to 100; 70 marks a lead qualified."},
	// Search theme vocabulary (searchthemes.KeyVocab, owner 2026-12-01): Codevertex's own services
	// by their page host, so their themes speak their market's words. Any tenant's offering on
	// another host or name is untouched; a tenant row adds or replaces entries.
	{"ads.search_themes.vocab", `{"*":{"min_monthly":10},` +
		`"truload.codevertexafrica.com":{"terms":["weighbridge software","axle load management","axle load weighing","truck weighing system","portable axle weighing scales","weighbridge management system","vehicle overload control","logistics software"],"avoid":["books","book","library"],"near_me":false},` +
		`"books.codevertexafrica.com":{"terms":["accounting software","invoicing software","billing software","financial management software","m-pesa reconciliation","payment reconciliation software","small business accounting software","cloud accounting software"],"avoid":["books","book","bookkeeping","library","bookshop"],"near_me":false},` +
		`"erp.codevertexafrica.com":{"terms":["erp software","erp system","hr and payroll software","procurement software","crm software"],"avoid":["books","book","library"],"near_me":false},` +
		`"pos.codevertexafrica.com":{"terms":["pos system","point of sale system","pos software","restaurant pos system","retail pos system","inventory management software"],"avoid":["books","book","library"],"near_me":false}}`,
		"json", "Search theme vocabulary per offering, keyed by the offering page's host or its name in lower case, \"*\" for the whole business: terms (used first), avoid (words its themes never carry), near_me, and under \"*\" min_monthly (fewest Keyword Planner monthly searches for an idea)."},
	{adsetup.KeyAutoVideoUpload, "on", "string", "The auto-optimiser sends approved Studio videos of 10 seconds or more to Google Ads by itself and adds them to the asset groups about the same thing, up to the video limit (on or off)."},
	{adsetup.KeyAutoVideoShapes, "on", "string", "For each shape (wide, square, tall) an asset group has no video in, the auto-optimiser makes a copy of the newest approved video about the same thing, whole beside a panel in the brand colour, and sends it to Google Ads. Free, no AI credits (on or off)."},
	{adsetup.KeyVideosPerRun, "3", "int", "Videos the auto-optimiser sends to Google Ads per account and day (1 to 15)."},
	{adsetup.KeyAutoLogos, "on", "string", "The auto-optimiser adds the business's logo to running Performance Max campaigns, square and landscape (on or off)."},
	{adsetup.KeyLogoVersions, "5", "int", "Logos of each shape a Performance Max campaign should have, in the layouts the logo allows (1 to 5, Google's limit)."},
	{adsetup.KeyAutoSitelinks, "on", "string", "The auto-optimiser adds sitelinks and callouts to every running Google campaign from the business's own pages and services, on the domain its ads open (on or off)."},
	{adsetup.KeyAutoFunnels, "on", "string", "The auto-optimiser makes a lead page (name, phone and email form) for a running Google campaign whose ads open no page of the business, from the offerings its texts name (on or off)."},
	{adsetup.KeyWantSitelinks, "6", "int", "Sitelinks the auto-optimiser aims for on each running Google campaign (2 to 20; Google advises 6 or more)."},
	{adsetup.KeyWantCallouts, "4", "int", "Callouts the auto-optimiser aims for on each running Google campaign (0 to 20)."},
	{"ads.auto_optimise.crm_signals", "on", "string", "The audience signals the auto-optimiser adds also use the CRM (what leads asked about, deals won) on a plan that includes it (on or off)."},
	{adsetup.KeyAutoAudience, "on", "string", "The auto-optimiser adds an audience signal to running asset groups without one: people who search for the group's own search themes and the business's services, or browse its website (on or off)."},
	{adinterests.Key, "on", "string", "Meta ads with Advantage+ audience start from interests that fit the ad's offering, found in Meta's own interest list; Meta goes beyond them when it expects better results (on or off)."},
	// adsmanager.KeyPrepaidTax and DefaultPrepaidTax.
	{"ads.meta.prepaid_tax", `{"KE":16}`, "json", "Tax Meta takes off money loaded on a prepaid ad account, in percent by country of the account. MarketFlow tells people to pay that much more, so that the whole budget arrives. Add a country once its rate is seen on a real account."},
	{"ads.meta.advantage_creative", "on", "string", "Meta Advantage+ creative features on new Meta ads (on or off); a plan without the automatic improvements opts out."},
	{"ads.meta.advantage_audience", "on", "string", "Meta Advantage+ audience on new Meta ad sets (on: ages become suggestions, 18 to 25 minimum, up to 65; off: the ages hold)."},
	{"ads.meta.dynamic_creative", "off", "string", "Test my hooks and videos (on or off): a website boost of a business with a Meta pixel and the plan feature runs as one Meta dynamic creative ad mixing its hooks and videos, and the winner is read back. Off keeps every boost as it is."},
	{"ads.meta.dynamic_creative_event", "LEAD", "string", "The Meta pixel event a dynamic creative website boost optimises for (OFFSITE_CONVERSIONS, Meta's rule for dynamic creative), for example LEAD or CONTENT_VIEW."},
	{"ads.tiktok.smart_targeting", "on", "string", "TikTok Run ads: on keeps the ad group broad so TikTok's automatic targeting finds the audience (MarketFlow sets no interests or ages either way; the plan says so)."},
	{"ads.google.brand_guidelines", "on", "string", "New Performance Max campaigns use Google's brand guidelines: business name, logo and brand colours on the campaign (on or off; fixed once a campaign exists)."},
	// A running campaign's budget, limit and end date (plan section O; adcampaigns budget.go and
	// guard.go). Keys mirror adcampaigns.KeyBudgetTimeZone, KeyGuard, KeyGuardInterval, KeyGuardMax.
	{"ads.budget.time_zone", "Africa/Nairobi", "string", "Time zone of the end dates MarketFlow holds and of \"today\" on the campaign budget card (an IANA name). Tenants may set their own."},
	{"ads.budget_guard", "on", "string", "The budget guard pauses a campaign when the total limit or end date MarketFlow holds for it is reached, with a notice (on or off; a tenant row may turn it off for that business)."},
	{"ads.budget_guard.interval", "30m", "string", "How often the budget guard checks the spend of campaigns with a limit MarketFlow holds (10m to 6h)."},
	{"ads.budget_guard.max_campaigns", "100", "int", "Most campaigns the budget guard checks in one run (1 to 1000)."},
	// The daily budget throttle near a held limit (adcampaigns throttle.go; KeyGuardNear,
	// KeyGuardOverdelivery, KeyGuardMinDailyPrefix).
	{"ads.budget_guard.near_interval", "10m", "string", "How often the budget guard checks a campaign whose limit is near, whatever the wait after failures (2m to 30m, never longer than the interval)."},
	{"ads.budget_guard.overdelivery", "2", "string", "How many times its daily budget a platform may spend in a day. Near a limit MarketFlow holds, the daily budget is what is left divided by this (1 to 4; Google's rule is 2)."},
	{"ads.budget_guard.min_daily.google", "1 USD", "string", "Lowest daily budget MarketFlow sets on Google near a limit it holds; under it the campaign is paused (\"<amount> <currency>\"; Google publishes no minimum)."},
	{"ads.budget_guard.min_daily.meta", "1 USD", "string", "Lowest daily budget MarketFlow sets on Meta near a limit it holds; under it the campaign is paused (\"<amount> <currency>\")."},
	{"ads.budget_guard.min_daily.tiktok", "20 USD", "string", "Lowest daily budget MarketFlow sets on TikTok near a limit it holds; under it the campaign is paused (\"<amount> <currency>\"; TikTok's ad group minimum)."},
	// Budget moves between a Run ads plan's Google and TikTok parts (Sprint 19; adcampaigns
	// rebalance.go). Keys mirror adcampaigns.KeyRebalance and KeyRebalanceEvery.
	{"ads.rebalance", "on", "string", "Moves part of the budget from a Run ads plan's costlier platform to the one whose results cost less (Google Ads and TikTok, after 48 hours and the minimum spend, the plan's total unchanged, with a notice and Undo); on or off, a tenant row may turn it off."},
	{"ads.rebalance.every", "48h", "string", "Shortest time between two budget moves of one Run ads plan (24h to 14 days)."},
	// Google recommendations and Customer Match (plan section N; adsetup auto_recs.go,
	// auto_customer_match.go). Tenants may set their own rows.
	{"ads.auto_optimise.google_recommendations.mode", "auto", "string", "Google's no-spend recommendations (assets, search ad texts, ad rotation): auto applies them on the daily run with Undo, approve makes them approval cards. Spend changes always wait for approval."},
	{"ads.customer_match", "on", "string", "Customer Match from consented contacts (Pro): one Approve, then the list is sent hashed every week and used as the asset groups' audience signal (on or off)."},
	{"ads.customer_match.refresh_days", "7", "int", "Days between Customer Match refreshes (1 to 30); opt-outs leave the list at the next refresh."},
	{"ads.customer_match.membership_days", "45", "int", "Days a person stays in the Customer Match list without being sent again (8 to 540): people MarketFlow can no longer name (erased) leave after this."},
	{"ads.customer_match.max_attempts", "5", "int", "Failed Customer Match refreshes in a row before MarketFlow stops and shows a Try again card (1 to 10; waits 1, 2, 4... days between them)."},
	// The consent check (consentreconfirm, owner 2026-12-01): contacts whose opt-in has no recorded
	// source are asked once to confirm it. A tenant row may lower the limits or set enabled false.
	{"contacts.consent_reconfirm", `{"enabled":true,"daily_cap":200,"batch":25,"pause_seconds":2,"max_attempts":3,"link_days":30,"every_minutes":10}`,
		"json", "Consent check: asks contacts whose marketing opt-in has no recorded source to confirm it, started by an admin from Settings. daily_cap a business a UTC day (1 to 5000), batch a turn (1 to 200), pause_seconds between sends, max_attempts per contact (1 to 10; waits 15, 30, 60 minutes), link_days the link works (1 to 90), every_minutes between turns (5 to 240)."},
	// Mirrors contacts.MarketingDefaultKey (contacts/marketing.go).
	{"contacts.marketing_default_on", "true", "bool", "Customers get holiday and birthday greetings until they turn messages off. News and offers always need the person's agreement. false keeps greetings too for people who agreed. Whoever turned messages off is left out either way. A tenant row may set its own."},
	{"storage.daily_write_cap", "20000", "int", "Platform-wide cap on files MarketFlow adds to storage in one UTC day (Brand images, Google-made pictures), a backstop over the plans' limits; 0 or off turns it off."},
	{runads.KeyGoogleBillingURL, runads.DefaultGoogleBillingURL, "string", "Google Ads billing page; {customer_id} is filled in where the link holds it."},
	{runads.KeyGoogleStatus, "ENABLED", "string", "Status a Google Ads campaign is created in after the owner confirms: ENABLED or PAUSED."},
	{runads.KeyGoogleBudgetMode, "total", "string", "Google Ads budget: total (a campaign total over the run, keeps the confirmed total) or daily (Google may spend twice it on any day)."},
}

// adsSetupDefaults are the platform defaults of the ads setup assistant (item 65), written only
// when missing. The provider links stay in code until an admin adds ads_setup.links.
var adsSetupDefaults = []configDefault{
	{adsetup.KeyActionName, "Qualified lead (MarketFlow)", "string", "Name of the Google Ads conversion the setup assistant creates and looks for."},
	{adsetup.KeyActionCategory, "QUALIFIED_LEAD", "string", "Google Ads category of that conversion."},
	{adsetup.KeyActionValue, "1", "float", "Value of a lead that has none of its own, in the ad account's currency."},
	{adsetup.KeyActionWindow, "90", "int", "Days after the click a lead still counts (1 to 90)."},
	{adsetup.KeyMinSitelinks, "4", "int", "Sitelinks every running Google campaign should have."},
	{adsetup.KeyMinCallouts, "2", "int", "Callouts every running Google campaign should have."},
	{adsetup.KeyListMin, "1000", "int", "Active members a Google customer list needs for customer lifecycle goals (Google Ads help 14007601, read 2026-11-24)."},
	{adsetup.KeyMatchMin, "6", "float", "Meta Event Match Quality to aim for (0 to 10)."},
	{adsetup.KeyPixelQuiet, "168h", "string", "A Meta pixel with no event for this long counts as quiet."},
	{adsetup.KeyFormQuestions, "FULL_NAME,PHONE,EMAIL", "string", "Questions on the Meta lead form the setup assistant creates."},
	{adsetup.KeyCache, "5m", "string", "How long a setup checklist is kept before the ad account is read again."},
	{adsetup.KeyAutoFix, "on", "string", "Whether MarketFlow makes the free set-up fixes of a connected ad account by itself (on or off); a tenant's row wins."},
	{adsetup.KeyAutoFixEvery, "24h", "string", "How often a set-up ad account is looked at again."},
	{adsetup.KeyAnswerWait, "40s", "string", "How long Try again and Check now hold the page before the work goes on in the background (1s to 50s; the page is cut off after 60 seconds)."},
	{adsetup.KeyLockDays, "7", "int", "Days after Facebook refused an ad until its owner confirms who they are in which MarketFlow asks once a day, with a test that makes no ad, whether it is over (1 to 7)."},
	{adsetup.KeyAutoLeads, "on", "string", "Whether those fixes include sending the business's leads to its own Meta pixel (on or off); a tenant's row wins. Off leaves a button for the business."},
	{adsetup.KeyAutoLeadsNotFor, "pharmacy", "string", "Business types that keep that button all the same, comma separated, or none: Meta's terms forbid data that tells of a person's health."},
	{adconversions.KeyVisits, "off", "string", "Whether a visit to a public page that came from a Meta or TikTok ad is told to the business's own pixel (on or off); a tenant's row wins. Turn it on only when the privacy and cookie policies say so."},
	{googleads.KeyUploadAPI, googleads.UploadAPIDataManager, "string", "API that sends conversions to Google: data_manager, or google_ads (the older call, closed to new accounts since 2026-06-15)."},
}

// leadDealDefaults are the platform defaults of deals made from leads, written only when missing.
var leadDealDefaults = []configDefault{
	{leads.DealFromLeadKey, "on", "string", "Whether a qualified or converted customer lead gets a deal (on or off); a tenant's row wins."},
	{leads.DealRepairKey, leads.DealRepairDefault.String(), "string", "How far back the worker looks for a qualified lead whose deal was not made."},
}

// configDefault is one platform service_config row.
type configDefault struct{ key, value, typ, desc string }

// seedConfigDefaults writes the missing platform rows, keeping any value an admin changed.
func seedConfigDefaults(ctx context.Context, client *ent.Client, defaults []configDefault) int {
	n := 0
	for _, d := range defaults {
		exists, err := client.ServiceConfig.Query().Where(serviceconfig.ConfigKey(d.key), serviceconfig.TenantIDIsNil()).Exist(ctx)
		if err != nil || exists {
			continue
		}
		if _, err := client.ServiceConfig.Create().SetConfigKey(d.key).SetConfigValue(d.value).SetConfigType(d.typ).
			SetDescription(d.desc).Save(ctx); err != nil {
			log.Printf("  failed to seed %s: %v", d.key, err)
			continue
		}
		n++
	}
	return n
}

// seedLeadResponseDefaults writes the missing platform rows and records the start time.
func seedLeadResponseDefaults(ctx context.Context, client *ent.Client) int {
	n := 0
	for _, d := range leadResponseDefaults {
		exists, err := client.ServiceConfig.Query().Where(serviceconfig.ConfigKey(d.key), serviceconfig.TenantIDIsNil()).Exist(ctx)
		if err != nil || exists {
			continue
		}
		if _, err := client.ServiceConfig.Create().SetConfigKey(d.key).SetConfigValue(d.value).SetConfigType(d.typ).
			SetDescription(d.desc).Save(ctx); err != nil {
			log.Printf("  failed to seed %s: %v", d.key, err)
			continue
		}
		n++
	}
	if _, err := leadresponse.EnsureStartedAt(ctx, client, time.Now()); err != nil {
		log.Printf("  lead response start time not recorded: %v", err)
	}
	return n
}
