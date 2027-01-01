package marketingos

import (
	"context"
	"strings"
	"testing"

	"go.uber.org/zap"
)

// A Forever distributor's visitor gets the featured products of its page, each with the shop link
// that carries its own distributor number, and the page, booking, shop and join links. The town
// comes from the profile when the account has no office.
func TestBusinessFactsCarryForeverProductsAndLinks(t *testing.T) {
	db := openDB(t)
	ctx := context.Background()
	tid := seedTenant(t, db)
	db.Tenant.UpdateOneID(tid).SetBusinessType("flp").SetFboDistribID("254200099999").SetCountry("KE").
		SetMetadata(map[string]any{"business_city": "Nairobi"}).ExecX(ctx)

	got, err := NewService(db, nil, zap.NewNop()).WithPortal("https://portal.example/").BusinessFacts(ctx, tid)
	if err != nil {
		t.Fatal(err)
	}
	if got.Assistant.Name == "" || !strings.HasPrefix(got.Assistant.Line, got.Assistant.Name) {
		t.Errorf("who the chat speaks as is missing: %+v", got.Assistant)
	}
	if len(got.Offerings) < 5 || len(got.Offerings) > maxFactOfferings {
		t.Fatalf("the featured products are missing: %d", len(got.Offerings))
	}
	for _, o := range got.Offerings {
		if o.Name == "" || !strings.HasPrefix(o.Link, "https://shop.foreverliving.com/") ||
			!strings.Contains(o.Link, "distribID=254200099999") || !strings.Contains(o.Link, "itemCode=") {
			t.Errorf("offering without its own link: %+v", o)
		}
	}
	if got.PageURL != "https://portal.example/p/254200099999" || !strings.HasPrefix(got.BookingURL, "https://portal.example/book/") {
		t.Errorf("page %q booking %q", got.PageURL, got.BookingURL)
	}
	if !strings.Contains(got.ShopURL, "distribID=254200099999") || !strings.Contains(got.JoinURL, "join.foreverliving.com") {
		t.Errorf("shop %q join %q", got.ShopURL, got.JoinURL)
	}
	if got.City != "Nairobi" {
		t.Errorf("town = %q", got.City)
	}
}

// Another business gets its own items with the price and link it typed, never a Forever link, and
// no booking link when it switched the page off.
func TestBusinessFactsCarryOwnOfferings(t *testing.T) {
	db := openDB(t)
	ctx := context.Background()
	tid := seedTenant(t, db)
	db.Tenant.UpdateOneID(tid).SetMetadata(map[string]any{
		"booking_enabled": false,
		"offerings": []any{
			map[string]any{"name": "Shea lotion", "price_label": "KES 850", "url": "https://shop.example/shea", "description": "250 ml"},
			map[string]any{"name": " ", "description": "no name"},
			map[string]any{"name": "Gift box", "flp_item_code": "015"},
		},
	}).ExecX(ctx)

	got, err := NewService(db, nil, zap.NewNop()).WithPortal("https://portal.example").BusinessFacts(ctx, tid)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Offerings) != 2 || got.Offerings[0] != (FactOffering{Name: "Shea lotion", Description: "250 ml", Price: "KES 850", Link: "https://shop.example/shea"}) ||
		got.Offerings[1].Link != "" {
		t.Fatalf("offerings = %+v", got.Offerings)
	}
	if got.PageURL+got.BookingURL+got.ShopURL+got.JoinURL != "" {
		t.Fatalf("a link the business does not have: %+v", got)
	}
}
