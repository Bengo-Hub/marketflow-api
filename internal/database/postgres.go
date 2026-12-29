package database

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"entgo.io/ent/dialect/sql/schema"
	"github.com/bengobox/marketflow-api/internal/config"
	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/migrate"
	_ "github.com/jackc/pgx/v5/stdlib" // register pgx driver
)

// NewClient initialises an Ent client backed by PostgreSQL.
// Returns both the Ent client and the underlying *sql.DB for use by the outbox repository.
func NewClient(ctx context.Context, cfg config.DatabaseConfig) (*ent.Client, *sql.DB, error) {
	db, err := sql.Open("pgx", cfg.URL)
	if err != nil {
		return nil, nil, fmt.Errorf("open postgres connection: %w", err)
	}

	db.SetMaxOpenConns(cfg.MaxOpenConns)
	db.SetMaxIdleConns(cfg.MaxIdleConns)
	db.SetConnMaxLifetime(cfg.ConnMaxLifetime)
	db.SetConnMaxIdleTime(1 * time.Minute)

	if err := db.PingContext(ctx); err != nil {
		return nil, nil, fmt.Errorf("ping postgres: %w", err)
	}

	drv := entsql.OpenDB(dialect.Postgres, db)
	client := ent.NewClient(ent.Driver(drv))
	return client, db, nil
}

// ApplyFixups runs idempotent DDL for tables Ent does not model, after RunMigrations and under
// the same advisory lock. Schema.Create never executes the versioned .sql files, so anything a
// raw table needs must be here.
//
// kb_embeddings_entry_chunk: the embedding upsert uses ON CONFLICT (entry_id, chunk_index), and
// the 2026-04-09 table had no unique index for it, so every write failed and no knowledge base
// entry had an embedding until 2026-11-20 (Vera answered nothing from the knowledge base).
//
// kb_embeddings_vector_idx: the 2026-04-09 ivfflat index (lists 100) scanned one list at probes 1
// before the tenant filter, so searches returned 0 to 2 of 5 rows. marketflow-ai's two knowledge
// searches have been exact over the tenant's rows since 2026-12-24 (marketflow-ai 5bb0259), so the
// index served no query and only cost writes. Dropped by the owner's choice (2026-12-24); an HNSW
// index can come back if the knowledge base grows past exact search.
func ApplyFixups(ctx context.Context, db *sql.DB) error {
	for _, s := range fixups {
		if _, err := db.ExecContext(ctx, s); err != nil {
			return fmt.Errorf("fixup %q: %w", s, err)
		}
	}
	return nil
}

// fixups are ApplyFixups' statements, in order. Each must be idempotent.
var fixups = []string{
	`CREATE UNIQUE INDEX IF NOT EXISTS kb_embeddings_entry_chunk ON knowledge_base_embeddings (entry_id, chunk_index)`,
	`DROP INDEX IF EXISTS kb_embeddings_vector_idx`,
	// Platform templates are inherited, never copied (owner, 2026-12-02). The uncustomised
	// copies of the default follow-up made before that (metadata inherit=true) are removed: their
	// enrolments move to the platform template they copied, then the copies go. Idempotent.
	`UPDATE nurture_enrollments e SET sequence_id = t.id
		   FROM nurture_sequences s JOIN nurture_sequences t ON t.id::text = s.metadata->>'copied_from' AND t.scope = 'platform'
		  WHERE e.sequence_id = s.id AND s.scope = 'tenant'
		    AND s.metadata->>'default_follow_up' = 'true' AND s.metadata->>'inherit' = 'true'`,
	`DELETE FROM nurture_sequences s
		  WHERE s.scope = 'tenant' AND s.metadata->>'default_follow_up' = 'true' AND s.metadata->>'inherit' = 'true'
		    AND EXISTS (SELECT 1 FROM nurture_sequences t WHERE t.id::text = s.metadata->>'copied_from' AND t.scope = 'platform')
		    AND NOT EXISTS (SELECT 1 FROM nurture_enrollments e WHERE e.sequence_id = s.id)`,
	// Forever featured products are inherited (shareddefaults "offerings"). Four tenants kept an
	// untouched copy of the 2026-11 default, which would hide the products added since; a row
	// exactly equal to that copy is removed so the tenant follows the current list (owner,
	// 2026-12-04). An edited list is never equal, so it stays. Idempotent.
	`UPDATE tenants SET metadata = metadata - 'offerings'
		  WHERE lower(business_type) = 'flp' AND metadata->'offerings' = '[{"cc": "0.103", "name": "Aloe Vera Gel", "image_url": "/images/public-profile/featured-products/aloe-vera-gel.jpg", "description": "Pure stabilized inner leaf gel for digestive wellness and natural hydration.", "flp_item_code": "015"}, {"cc": "0.163", "name": "Arctic Sea", "image_url": "/images/public-profile/featured-products/artic-sea.jpg", "description": "Omega-3 DHA & EPA for heart health, brain function, and joint support.", "flp_item_code": "376"}, {"cc": "0.278", "name": "Forever Kids", "image_url": "/images/public-profile/featured-products/forever-kids.jpg", "description": "Chewable phytonutrient-rich multivitamins designed for growing children.", "flp_item_code": "354"}, {"cc": "0.113", "name": "Avocado Soap", "image_url": "/images/public-profile/featured-products/avocado-soap.jpg", "description": "Moisturizing soap with natural avocado oil and aloe vera for soft, nourished skin.", "flp_item_code": "284"}, {"cc": "0.080", "name": "Bright Toothgel", "image_url": "/images/public-profile/featured-products/tooth-gel.jpg", "description": "Fluoride-free aloe vera toothgel for gentle whitening and lasting freshness.", "flp_item_code": "028"}, {"cc": "0.088", "name": "Forever Deodorant", "image_url": "/images/public-profile/featured-products/deordorant.jpg", "description": "Aluminum-free aloe vera deodorant for all-day freshness without harsh chemicals.", "flp_item_code": "067"}, {"cc": "0.046", "name": "Aloe Lips", "image_url": "/images/public-profile/featured-products/aloe-lips.jpg", "description": "Soothing aloe vera lip balm that moisturizes and protects lips all day long.", "flp_item_code": "022"}]'::jsonb`,
	// Order count, last order date and customer stage of every buyer on the CRM timeline: nothing
	// wrote them before contacts.RecordPurchase (2026-12-29), so segments by purchase were empty.
	// It also counts a purchase whose update failed. Idempotent: a buyer already right is not touched.
	`UPDATE contacts c SET
		   last_order_at = GREATEST(c.last_order_at, a.newest),
		   total_orders = GREATEST(c.total_orders, a.n),
		   lifecycle_stage = CASE WHEN c.lifecycle_stage IN ('subscriber', 'lead', 'prospect') THEN 'customer' ELSE c.lifecycle_stage END
		   FROM (SELECT tenant_id, entity_id, max(performed_at) AS newest, count(*) AS n FROM activities
		          WHERE entity_type = 'contact' AND activity_type = 'order' GROUP BY tenant_id, entity_id) a
		  WHERE c.tenant_id = a.tenant_id AND c.id = a.entity_id
		    AND (c.last_order_at IS NULL OR c.last_order_at < a.newest OR c.total_orders < a.n)`,
	// The team setup no longer switches anyone off (owner, 2026-12-26), so the members it did switch
	// off come back on. The owner's own choices have no set_by and stay. Idempotent.
	`UPDATE custom_agents SET is_active = true
		  WHERE NOT is_active AND metadata->>'kind' = 'team_member' AND metadata->>'set_by' = 'team_setup'`,
	// The provider form saved its prefilled defaults as if they were a choice, so the competitor
	// research kept 5 searches a business and 3 and 50 ad details after the defaults grew
	// (2026-12-29). The untouched old values go; a value saved later stays. Idempotent.
	`DELETE FROM provider_settings
		  WHERE provider_type = 'adintel' AND provider_name = 'serpapi' AND is_platform AND updated_at < '2026-12-30'
		    AND (key, value) IN (('tenant_share', '5'), ('details_per_tenant', '3'), ('details_platform_monthly', '50'))`,
	// At most one customised copy of the default follow-up per tenant, ever.
	`CREATE UNIQUE INDEX IF NOT EXISTS nurture_sequences_one_default_copy ON nurture_sequences (tenant_id)
		  WHERE scope = 'tenant' AND (metadata->>'default_follow_up') = 'true'`,
}

// RunMigrations executes Atlas versioned migrations.
// Falls back to Ent auto-migrate if no versioned migrations are available.
func RunMigrations(ctx context.Context, client *ent.Client) error {
	return client.Schema.Create(ctx,
		schema.WithDir(migrate.Dir),
	)
}
