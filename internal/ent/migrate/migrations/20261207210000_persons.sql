-- One person across tenants (owner, 7 December 2026): the identity is stored once and each
-- tenant's contact links to it. Additive only; contacts stay as they are until linked.
-- Create "persons" table
CREATE TABLE "persons" ("id" uuid NOT NULL, "email" character varying NULL, "email_normalized" character varying NULL, "phone" character varying NULL, "phone_e164" character varying NULL, "first_name" character varying NULL, "last_name" character varying NULL, "created_at" timestamptz NOT NULL, "updated_at" timestamptz NOT NULL, PRIMARY KEY ("id"));
-- Create index "person_email_normalized" to table: "persons"
CREATE UNIQUE INDEX "person_email_normalized" ON "persons" ("email_normalized") WHERE ((email_normalized)::text <> ''::text);
-- Create index "person_phone_e164" to table: "persons"
CREATE UNIQUE INDEX "person_phone_e164" ON "persons" ("phone_e164") WHERE ((phone_e164)::text <> ''::text);
-- Modify "contacts" table
ALTER TABLE "contacts" ADD COLUMN "person_id" uuid NULL, ADD CONSTRAINT "contacts_persons_contacts" FOREIGN KEY ("person_id") REFERENCES "persons" ("id") ON UPDATE NO ACTION ON DELETE SET NULL;
-- Create index "contact_tenant_id_person_id" to table: "contacts"
CREATE UNIQUE INDEX "contact_tenant_id_person_id" ON "contacts" ("tenant_id", "person_id") WHERE (person_id IS NOT NULL);
