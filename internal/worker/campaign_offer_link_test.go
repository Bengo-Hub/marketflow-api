package worker

import (
	"context"
	"testing"

	"github.com/google/uuid"
)

// A lead from a boost's instant form gets that boost's landing page as its link.
func TestCampaignOfferLink(t *testing.T) {
	db := openWorkerTestDB(t)
	ctx := context.Background()
	tid := uuid.New()
	db.Tenant.Create().SetID(tid).SetName("Offer " + tid.String()).SetSlug("offer-" + tid.String()).SaveX(ctx)
	form := "form-" + tid.String()[:8]
	db.Campaign.Create().SetTenantID(tid).SetName("Kids coding").SetMetadata(map[string]any{
		"launch": map[string]any{"plan": map[string]any{"link": "https://example.com/digitika?category=kids#courses"},
			"state": map[string]any{"meta_lead_form_id": form}}}).SaveX(ctx)
	ld := db.Lead.Create().SetTenantID(tid).SetSource("meta_ad").SetLeadType("customer").
		SetMetadata(map[string]any{"meta_form_id": form}).SaveX(ctx)
	if got := campaignOfferLink(ctx, db, ld); got != "https://example.com/digitika?category=kids#courses" {
		t.Fatalf("got %q", got)
	}
	vars := resolveNurtureVariables(ctx, db, nil, ld, tid)
	if vars["profile_link"] != "https://example.com/digitika?category=kids#courses" || vars["offer_link"] == nil {
		t.Fatalf("follow-up links: profile %v offer %v", vars["profile_link"], vars["offer_link"])
	}
	// The greeting: a real first name, "there" when the field holds none (owner, 2027-01-01).
	for first, want := range map[string]string{"NJERI": "Njeri", "Customer 00": "there", "": "there"} {
		ld.FirstName = &first
		if vars := resolveNurtureVariables(ctx, db, nil, ld, tid); vars["first_name"] != want {
			t.Errorf("%q is greeted %v", first, vars["first_name"])
		}
	}
	other := db.Lead.Create().SetTenantID(tid).SetSource("website").SetLeadType("customer").SaveX(ctx)
	if got := campaignOfferLink(ctx, db, other); got != "" {
		t.Fatalf("a lead from no boost has no offer link: %q", got)
	}
}
