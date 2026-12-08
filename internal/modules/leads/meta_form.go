package leads

import (
	"time"

	"github.com/google/uuid"
)

// MetaFormLead is the ids-only lead for one Meta instant form submission, the same whether the
// leadgen webhook or the form poll (adsmanager.LeadPoll) found it. Its fixed id (MetaLeadID) makes
// the two paths, and Meta's redeliveries, one lead. The worker's MetaLeadEnricher fills in the
// person from /{leadgen_id} after lead.created.
func MetaFormLead(tenantID uuid.UUID, leadgenID, formID, pageID, adID, metaCampaignID, via string) CreateInput {
	in := CreateInput{
		TenantID: tenantID,
		Source:   "meta_ad",
		LeadType: "customer",
		Metadata: map[string]any{
			"webhook_source":   via,
			"webhook_received": time.Now().UTC().Format(time.RFC3339),
			"meta_leadgen_id":  leadgenID,
			"meta_form_id":     formID,
			"meta_page_id":     pageID,
			"meta_ad_id":       adID,
			"meta_campaign_id": metaCampaignID,
		},
	}
	if leadgenID != "" {
		id := MetaLeadID(tenantID, leadgenID)
		in.ID = &id
	}
	return in
}
