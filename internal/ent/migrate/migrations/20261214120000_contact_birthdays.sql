-- Contact birthdays (P2): month and day, optional year, kept per tenant. Additive only.
-- Modify "contacts" table
ALTER TABLE "contacts" ADD COLUMN "birth_month" bigint NULL, ADD COLUMN "birth_day" bigint NULL, ADD COLUMN "birth_year" bigint NULL;
-- Create index "contact_tenant_id_birth_month_birth_day" to table: "contacts"
CREATE INDEX "contact_tenant_id_birth_month_birth_day" ON "contacts" ("tenant_id", "birth_month", "birth_day");
