package schema

import (
	"time"

	"entgo.io/ent"
	"entgo.io/ent/dialect/entsql"
	"entgo.io/ent/schema/edge"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
	"github.com/google/uuid"
)

// Campaign holds the schema definition for the Campaign entity.
// Represents a Meta (Facebook/Instagram) ad campaign or manual marketing campaign.
type Campaign struct {
	ent.Schema
}

// Fields of the Campaign.
func (Campaign) Fields() []ent.Field {
	return []ent.Field{
		field.UUID("id", uuid.UUID{}).
			Default(uuid.New).
			Immutable(),
		field.UUID("tenant_id", uuid.UUID{}).
			Comment("Owning tenant (platform-owner tenant for scope='platform' templates)"),
		field.String("scope").
			Default("tenant").
			Comment("tenant = tenant-owned campaign | platform = shared template every tenant can clone (lead-gen, retargeting, recruitment starter templates)"),

		field.String("name").
			NotEmpty().
			Comment("Campaign display name"),
		field.String("campaign_type").
			Default("lead_gen").
			Comment("lead_gen | retargeting | recruitment | re_engagement"),
		field.String("platform").
			Default("meta").
			Comment("meta | manual | google"),
		field.String("status").
			Default("draft").
			Comment("draft | active | paused | completed | failed"),
		field.String("channel").
			Default("email").
			Comment("Delivery channel for this campaign: email | sms | whatsapp"),

		// Meta API references
		field.String("meta_campaign_id").
			Optional().
			Nillable().
			Comment("Facebook campaign ID"),
		field.String("meta_adset_id").
			Optional().
			Nillable().
			Comment("Facebook ad set ID"),
		field.String("meta_ad_id").
			Optional().
			Nillable().
			Comment("Facebook ad ID"),

		// Budget
		field.Float("budget_daily").
			Optional().
			Nillable().
			Comment("Daily budget in tenant's currency"),
		field.Float("budget_total").
			Optional().
			Nillable().
			Comment("Total campaign budget"),
		field.String("currency").
			Default("USD"),

		// Targeting
		field.JSON("target_audience", map[string]any{}).
			Optional().
			Comment("Age range, location, interests, etc."),
		field.UUID("funnel_id", uuid.UUID{}).
			Optional().
			Nillable().
			Comment("Landing funnel for this campaign"),

		// Schedule
		field.Time("start_date").
			Optional().
			Nillable(),
		field.Time("end_date").
			Optional().
			Nillable(),

		// Performance metrics (synced from Meta API)
		field.JSON("metrics", map[string]any{}).
			Optional().
			Comment("impressions, clicks, leads, cost, ctr, cpl, etc."),

		// Paid launch (Sprint 18): the ad account it runs on and the approved creative it boosts.
		// Columns because reports join on them; the launch stage, platform ids, review state and
		// funding check live in metadata.launch. No money is recorded here.
		field.UUID("connected_account_id", uuid.UUID{}).
			Optional().
			Nillable(),
		field.UUID("creative_version_id", uuid.UUID{}).
			Optional().
			Nillable(),
		field.JSON("metadata", map[string]any{}).
			Optional(),

		field.Time("created_at").
			Default(time.Now).
			Immutable(),
		field.Time("updated_at").
			Default(time.Now).
			UpdateDefault(time.Now),
	}
}

// Edges of the Campaign.
func (Campaign) Edges() []ent.Edge {
	return []ent.Edge{
		edge.From("tenant", Tenant.Type).
			Ref("campaigns").
			Field("tenant_id").
			Required().
			Unique(),
		edge.To("leads", Lead.Type),
		// A campaign's daily figures are deleted with it (campaigns.PurgeRecord). Cleared by the database
		// instead, they would read as a campaign made outside MarketFlow.
		edge.To("ad_metrics", AdMetrics.Type).
			Annotations(entsql.OnDelete(entsql.NoAction)),
	}
}

// Indexes of the Campaign.
func (Campaign) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("tenant_id", "status"),
		index.Fields("tenant_id", "campaign_type"),
		index.Fields("tenant_id", "platform"),
		index.Fields("meta_campaign_id"),
		// Leads and spend per boosted creative.
		index.Fields("tenant_id", "creative_version_id"),
		// The ads launch worker reads only boosts still launching.
		index.Fields("updated_at").
			StorageKey("campaigns_launching").
			Annotations(entsql.IndexWhere("((status)::text = 'launching'::text)")),
	}
}
