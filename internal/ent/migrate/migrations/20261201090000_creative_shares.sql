-- Create "creative_shares" table
CREATE TABLE "creative_shares" ("id" uuid NOT NULL, "source_tenant_id" uuid NOT NULL, "target_tenant_id" uuid NULL, "version_id" uuid NULL, "asset_id" uuid NULL, "direction" character varying NOT NULL, "status" character varying NOT NULL DEFAULT 'pending', "code" character varying NULL, "code_id" uuid NULL, "note" character varying(500) NULL, "requested_by" character varying NULL, "decided_by" character varying NULL, "decided_at" timestamptz NULL, "ended_by" character varying NULL, "ended_at" timestamptz NULL, "end_reason" character varying(300) NULL, "expires_at" timestamptz NULL, "metadata" jsonb NULL, "created_at" timestamptz NOT NULL, "updated_at" timestamptz NOT NULL, PRIMARY KEY ("id"));
-- Create index "creative_shares_code_key" to table: "creative_shares"
CREATE UNIQUE INDEX "creative_shares_code_key" ON "creative_shares" ("code");
-- Create index "creativeshare_source_tenant_id_status_created_at" to table: "creative_shares"
CREATE INDEX "creativeshare_source_tenant_id_status_created_at" ON "creative_shares" ("source_tenant_id", "status", "created_at");
-- Create index "creativeshare_target_tenant_id_status_created_at" to table: "creative_shares"
CREATE INDEX "creativeshare_target_tenant_id_status_created_at" ON "creative_shares" ("target_tenant_id", "status", "created_at");
-- Create index "creativeshare_version_id_status" to table: "creative_shares"
CREATE INDEX "creativeshare_version_id_status" ON "creative_shares" ("version_id", "status");
-- Create index "creativeshare_live_pair" to table: "creative_shares"
CREATE UNIQUE INDEX "creativeshare_live_pair" ON "creative_shares" ("version_id", "target_tenant_id") WHERE ((status)::text = ANY ((ARRAY['pending'::character varying, 'active'::character varying])::text[]));
