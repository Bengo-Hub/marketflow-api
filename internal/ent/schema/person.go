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

// Person is one real customer across every tenant (owner, 7 December 2026): the identity only,
// name, email and phone, stored once. Each tenant reaches a person through its own Contact row,
// the link, which keeps everything that belongs to that tenant (consent, tags, stage, totals,
// notes) and the id other services hold as crm_contact_id. A tenant never sees which other
// tenants link to the same person.
//
// Uniqueness is platform-wide on the normalised email and the E.164 phone. When a new contact's
// email matches one person and its phone another, it links by phone and the clash is flagged on
// the contact for review, never merged on its own.
type Person struct {
	ent.Schema
}

// Fields of the Person.
func (Person) Fields() []ent.Field {
	return []ent.Field{
		field.UUID("id", uuid.UUID{}).Default(uuid.New).Immutable(),
		field.String("email").Optional().Nillable().Comment("as first given"),
		field.String("email_normalized").Optional().Nillable().Comment("lower(trim(email)); unique across the platform"),
		field.String("phone").Optional().Nillable().Comment("as first given"),
		field.String("phone_e164").Optional().Nillable().Comment("E.164, numbers without a country code read as Kenyan; unique across the platform"),
		field.String("first_name").Optional().Nillable(),
		field.String("last_name").Optional().Nillable(),
		field.Time("created_at").Default(time.Now).Immutable(),
		field.Time("updated_at").Default(time.Now).UpdateDefault(time.Now),
	}
}

// Edges of the Person.
func (Person) Edges() []ent.Edge {
	return []ent.Edge{
		edge.To("contacts", Contact.Type),
	}
}

// Indexes of the Person.
func (Person) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("email_normalized").Unique().
			Annotations(entsql.IndexWhere("((email_normalized)::text <> ''::text)")),
		index.Fields("phone_e164").Unique().
			Annotations(entsql.IndexWhere("((phone_e164)::text <> ''::text)")),
	}
}
