package schema

import (
	"time"

	"entgo.io/ent"
	"entgo.io/ent/dialect/entsql"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
	"github.com/google/uuid"
)

// CreativeShare is one business's consent to let another business post one of its approved
// Studio videos (owner, 2026-12-01: "link the video rather than duplicate"). The video stays the
// source's: the target's posts read the source's file through this row, and nothing is copied.
//
// A row is one of three kinds (direction):
//   - request: the target's admin asked the source (by its username or a share code); the source's
//     admin approves or declines. A request by username names no video until the source picks one.
//   - offer: the source's admin offered one video to a named business; the target's admin accepts.
//   - code: a share code the source made for one video; each business that enters it makes its
//     own request row, so one video can be shared with several businesses.
//
// States: open and closed (a code); pending, then active, declined, cancelled or expired (a
// request or an offer); active ends as revoked (either side) or ended (the share's time is up, or
// the source deleted the ad).
type CreativeShare struct {
	ent.Schema
}

// Fields of the CreativeShare.
func (CreativeShare) Fields() []ent.Field {
	return []ent.Field{
		field.UUID("id", uuid.UUID{}).
			Default(uuid.New).
			Immutable(),
		field.UUID("source_tenant_id", uuid.UUID{}).
			Comment("the business that owns the video"),
		field.UUID("target_tenant_id", uuid.UUID{}).
			Optional().
			Nillable().
			Comment("the business allowed to post it; empty on a share code"),
		field.UUID("version_id", uuid.UUID{}).
			Optional().
			Nillable().
			Comment("the source's approved creative_versions.id; empty on a request by username until approved"),
		field.UUID("asset_id", uuid.UUID{}).
			Optional().
			Nillable().
			Comment("the source's creative_assets.id of the video file, set when the share is active"),
		field.String("direction").
			Comment("request | offer | code"),
		field.String("status").
			Default("pending").
			Comment("open | closed | pending | active | declined | cancelled | expired | revoked | ended"),
		field.String("code").
			Optional().
			Nillable().
			Unique().
			Comment("a share code (direction code only)"),
		field.UUID("code_id", uuid.UUID{}).
			Optional().
			Nillable().
			Comment("the code row a request came from"),
		field.String("note").
			Optional().
			MaxLen(500),
		field.String("requested_by").
			Optional().
			Comment("who asked or offered (email, else subject)"),
		field.String("decided_by").
			Optional(),
		field.Time("decided_at").
			Optional().
			Nillable(),
		field.String("ended_by").
			Optional(),
		field.Time("ended_at").
			Optional().
			Nillable(),
		field.String("end_reason").
			Optional().
			MaxLen(300),
		field.Time("expires_at").
			Optional().
			Nillable().
			Comment("when a pending row, a code or an active share runs out"),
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

// Indexes of the CreativeShare.
func (CreativeShare) Indexes() []ent.Index {
	return []ent.Index{
		// Each side's list, by state.
		index.Fields("source_tenant_id", "status", "created_at"),
		index.Fields("target_tenant_id", "status", "created_at"),
		// The media guards: is this version shared right now.
		index.Fields("version_id", "status"),
		// One live share of a video per business: two requests or offers for the same video and
		// business cannot both be pending or active. The predicate is written exactly as Postgres
		// stores it: a "(ARRAY[...])::text[]" cast is folded into each element when the index is
		// made, so writing it that way read back different and every migrate rebuilt the index.
		index.Fields("version_id", "target_tenant_id").
			Unique().
			StorageKey("creativeshare_live_pair").
			Annotations(entsql.IndexWhere("((status)::text = ANY (ARRAY[('pending'::character varying)::text, ('active'::character varying)::text]))")),
	}
}
