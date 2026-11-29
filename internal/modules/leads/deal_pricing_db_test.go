package leads

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent/deal"
	"github.com/bengobox/marketflow-api/internal/modules/deals"
)

// A lead's deal links the catalogue line it asked about: a priced one sets the amount, an uncosted
// service is linked and flagged as needing a quote, and a lead matching nothing is a custom quote,
// never a silent zero.
func TestLeadDealPrefillsFromCatalogue(t *testing.T) {
	svc, db := newLeadsTestService(t)
	ctx := context.Background()
	tid := seedDealsTenant(t, db)
	db.Tenant.UpdateOneID(tid).SetMetadata(map[string]any{"currency": "KES"}).ExecX(ctx)
	price := 15000.0
	catalogue := []deals.PriceOption{
		{Source: "website", SourceID: "software", Kind: "SERVICE", Name: "Web and mobile apps"},
		{Source: "website", SourceID: "dm-class", Kind: "COURSE", Name: "Digital Marketing Masterclass", CatalogPrice: &price},
	}
	svc.WithDealPricing(deals.NewService(db, zap.NewNop()).WithPriceSources(
		func(context.Context, uuid.UUID, string) ([]deals.PriceOption, error) { return catalogue, nil }))

	qualified := "qualified"
	leadDeal := func(first, interest, service string) *deals.Priced {
		t.Helper()
		b := db.Lead.Create().SetTenantID(tid).SetFirstName(first).SetEmail(first + "@example.com").SetInterest(interest)
		if service != "" {
			b.SetMetadata(map[string]any{"service": service})
		}
		l := b.SaveX(ctx)
		if _, err := svc.Update(ctx, tid, l.ID, UpdateInput{Status: &qualified}); err != nil {
			t.Fatal(err)
		}
		d := db.Deal.Query().Where(deal.TenantID(tid), deal.LeadID(l.ID)).OnlyX(ctx)
		return &deals.Priced{Metadata: d.Metadata, Value: d.Value}
	}

	course := leadDeal("Amina", "Digital Marketing Masterclass", "")
	if course.Value == nil || *course.Value != 15000 || course.Metadata[deals.MetaNeedsQuote] != false {
		t.Fatalf("course deal: %v %v", course.Value, course.Metadata)
	}
	software := leadDeal("Owen", "Web and mobile apps", "software")
	lines := deals.ParseLineItems(software.Metadata)
	if len(lines) != 1 || lines[0].SourceID != "software" || software.Metadata[deals.MetaNeedsQuote] != true ||
		software.Metadata[deals.MetaPricing] != deals.PricingLinked || software.Metadata["source"] != "lead" {
		t.Fatalf("software deal: %v %v", software.Value, software.Metadata)
	}
	other := leadDeal("Kip", "cloud hosting", "")
	if other.Value != nil || other.Metadata[deals.MetaNeedsQuote] != true || other.Metadata[deals.MetaPricing] != deals.PricingCustom {
		t.Fatalf("unmatched deal: %v %v", other.Value, other.Metadata)
	}

	// A tenant can turn the prefill off.
	db.ServiceConfig.Create().SetTenantID(tid).SetConfigKey(DealPrefillKey).SetConfigValue("off").SetConfigType("string").ExecX(ctx)
	off := leadDeal("Wanjiru", "Digital Marketing Masterclass", "")
	if off.Value != nil || len(deals.ParseLineItems(off.Metadata)) != 0 {
		t.Fatalf("prefill off: %v %v", off.Value, off.Metadata)
	}
}
