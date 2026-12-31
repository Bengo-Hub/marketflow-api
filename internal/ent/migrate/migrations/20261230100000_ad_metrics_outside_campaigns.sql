-- Daily figures of ad campaigns made outside MarketFlow: such a row has no campaign of ours.
-- Modify "ad_metrics" table
ALTER TABLE "ad_metrics" ALTER COLUMN "campaign_id" DROP NOT NULL;
-- Create index "admetrics_outside_campaign_day" to table: "ad_metrics"
CREATE UNIQUE INDEX "admetrics_outside_campaign_day" ON "ad_metrics" ("tenant_id", "platform", "external_campaign_id", "date") WHERE (campaign_id IS NULL);
