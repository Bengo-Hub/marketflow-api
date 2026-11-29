package deals

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent/serviceconfig"
)

func fp(v float64) *float64 { return &v }

func TestApplyPricingLinkedSumsLines(t *testing.T) {
	meta := map[string]any{"source": "lead", MetaLineItems: []any{
		map[string]any{"source": "plan", "source_id": "MF_GROWTH", "name": "MarketFlow Growth", "unit_price": 4500.0, "quantity": 2.0, "catalog_price": 5000.0},
		map[string]any{"source": "inventory", "name": "Setup", "unit_price": 1000.0},
	}}
	p := ApplyPricing(meta, fp(1)) // the client's value is ignored for linked lines
	if p.Value == nil || *p.Value != 10000 {
		t.Fatalf("value = %v, want 10000", p.Value)
	}
	if p.Metadata[MetaPricing] != PricingLinked || p.Metadata[MetaNeedsQuote] != false || p.Metadata["source"] != "lead" {
		t.Fatalf("metadata = %v", p.Metadata)
	}
	lines := ParseLineItems(p.Metadata)
	if len(lines) != 2 || lines[0].CatalogPrice == nil || *lines[0].CatalogPrice != 5000 || lines[1].Quantity != 1 {
		t.Fatalf("lines = %+v", lines)
	}
	if _, has := meta[MetaPricing]; has {
		t.Fatal("ApplyPricing changed its input")
	}
}

func TestApplyPricingUncostedLineNeedsQuote(t *testing.T) {
	p := ApplyPricing(map[string]any{MetaLineItems: []LineItem{{Source: "website", SourceID: "software", Name: "Web and mobile apps", Quantity: 1}}}, nil)
	if p.Value == nil || *p.Value != 0 || p.Metadata[MetaNeedsQuote] != true || p.Metadata[MetaPricing] != PricingLinked {
		t.Fatalf("got value %v meta %v", p.Value, p.Metadata)
	}
}

func TestApplyPricingCustom(t *testing.T) {
	lines := []any{map[string]any{"name": "Web and mobile apps", "unit_price": nil}}
	p := ApplyPricing(map[string]any{MetaPricing: PricingCustom, MetaLineItems: lines}, fp(250000.456))
	if *p.Value != 250000.46 || p.Metadata[MetaNeedsQuote] != false || p.Metadata[MetaPricing] != PricingCustom {
		t.Fatalf("got value %v meta %v", *p.Value, p.Metadata)
	}
	none := ApplyPricing(nil, nil)
	if none.Value != nil || none.Metadata[MetaNeedsQuote] != true || none.Metadata[MetaPricing] != PricingCustom {
		t.Fatalf("no pricing: %v %v", none.Value, none.Metadata)
	}
	neg := ApplyPricing(nil, fp(-5))
	if *neg.Value != 0 || neg.Metadata[MetaNeedsQuote] != true {
		t.Fatalf("negative value: %v", *neg.Value)
	}
}

func TestMatchOption(t *testing.T) {
	opts := []PriceOption{
		{Source: "website", SourceID: "pos", Name: "Duka POS"},
		{Source: "website", SourceID: "software", Name: "Web and mobile apps"},
		{Source: "website", SourceID: "digital-marketing", Name: "Digital Marketing Masterclass", CatalogPrice: fp(15000)},
		{Source: "plan", SourceID: "MF_STARTER", Name: "MarketFlow Starter", CatalogPrice: fp(2500)},
	}
	cases := []struct {
		terms []string
		want  string
	}{
		{[]string{"Web and mobile apps", "software"}, "software"},
		{[]string{"", "software"}, "software"},
		{[]string{"I want the digital marketing masterclass please"}, "digital-marketing"},
		{[]string{"marketflow starter"}, "MF_STARTER"},
		{[]string{"Web & Mobile Apps"}, "software"},
		{[]string{"cloud hosting"}, ""},
		{nil, ""},
	}
	for _, c := range cases {
		got := MatchOption(opts, c.terms...)
		if (got == nil && c.want != "") || (got != nil && got.SourceID != c.want) {
			t.Errorf("MatchOption(%q) = %+v, want %q", c.terms, got, c.want)
		}
	}
}

func TestMergeMetadata(t *testing.T) {
	got := mergeMetadata(map[string]any{"source": "lead", "x": 1}, map[string]any{"x": nil, "y": 2})
	if got["source"] != "lead" || got["y"] != 2 {
		t.Fatalf("got %v", got)
	}
	if _, ok := got["x"]; ok {
		t.Fatal("null did not remove the key")
	}
}

// Options are asked at once, converted to the deal currency, and a slow or failing source is left
// out within the budget.
func TestPriceOptionsConvertsAndSkipsSlowSources(t *testing.T) {
	db := openDealsDB(t)
	f := newDealsFixture(t, db)
	ctx := context.Background()
	svc := NewService(db, zap.NewNop()).WithConverter(func(_ context.Context, amount float64, from, to string) (float64, error) {
		if from == "USD" && to == "KES" {
			return amount * 130, nil
		}
		return 0, errors.New("no rate")
	}).WithPriceSources(
		func(context.Context, uuid.UUID, string) ([]PriceOption, error) {
			return []PriceOption{{Source: "inventory", SourceID: "1", Name: "Shea butter", CatalogPrice: fp(850)}}, nil
		},
		func(context.Context, uuid.UUID, string) ([]PriceOption, error) {
			return []PriceOption{{Source: "plan", SourceID: "P", Name: "Pro plan", CatalogPrice: fp(10), CatalogCurrency: "USD"},
				{Source: "plan", SourceID: "E", Name: "Euro plan", CatalogPrice: fp(10), CatalogCurrency: "EUR"}}, nil
		},
		func(ctx context.Context, _ uuid.UUID, _ string) ([]PriceOption, error) {
			<-ctx.Done()
			return []PriceOption{{Source: "slow", Name: "Late"}}, nil
		},
		func(context.Context, uuid.UUID, string) ([]PriceOption, error) { return nil, errors.New("down") },
	)
	db.ServiceConfig.Create().SetTenantID(f.tenant).SetConfigKey(PriceBudgetKey).SetConfigValue("300ms").SetConfigType("string").ExecX(ctx)
	t.Cleanup(func() {
		_, _ = db.ServiceConfig.Delete().Where(serviceconfig.TenantID(f.tenant)).Exec(context.Background())
	})
	start := time.Now()
	list, cur, err := svc.PriceOptions(ctx, f.tenant, "", "KES")
	if err != nil || cur != "KES" {
		t.Fatalf("err %v cur %s", err, cur)
	}
	if time.Since(start) > 3*time.Second {
		t.Fatal("the slow source held the answer past the budget")
	}
	if len(list) != 3 {
		t.Fatalf("got %d options: %+v", len(list), list)
	}
	byID := map[string]PriceOption{}
	for _, o := range list {
		byID[o.SourceID] = o
	}
	if o := byID["1"]; o.UnitPrice == nil || *o.UnitPrice != 850 || o.CatalogCurrency != "KES" {
		t.Errorf("tenant-currency item: %+v", o)
	}
	if o := byID["P"]; o.UnitPrice == nil || *o.UnitPrice != 1300 || *o.CatalogPrice != 10 {
		t.Errorf("converted plan: %+v", o)
	}
	if o := byID["E"]; o.UnitPrice != nil {
		t.Errorf("a plan with no rate must have no unit price: %+v", o)
	}
	filtered, _, _ := svc.PriceOptions(ctx, f.tenant, "shea", "")
	if len(filtered) != 1 || filtered[0].SourceID != "1" {
		t.Errorf("filtered = %+v", filtered)
	}
}

// Creating and editing a deal settles its value from its lines, keeps its other metadata, and the
// stage totals use the same amounts in the tenant's currency.
func TestDealPricingAndStageTotals(t *testing.T) {
	db := openDealsDB(t)
	f := newDealsFixture(t, db)
	ctx := context.Background()
	db.Tenant.UpdateOneID(f.tenant).SetMetadata(map[string]any{"currency": "KES"}).ExecX(ctx)
	svc := NewService(db, zap.NewNop()).WithConverter(func(_ context.Context, amount float64, from, to string) (float64, error) {
		if from == "USD" && to == "KES" {
			return amount * 130, nil
		}
		return 0, errors.New("no rate")
	})

	linked, err := svc.Create(ctx, CreateInput{TenantID: f.tenant, Title: "Growth plan", PipelineID: f.pipe, StageID: f.stage1,
		Metadata: map[string]any{"source": "lead", MetaLineItems: []any{map[string]any{"name": "Growth", "unit_price": 5000.0, "quantity": 3.0}}}})
	if err != nil {
		t.Fatal(err)
	}
	if linked.Value == nil || *linked.Value != 15000 || linked.Currency != "KES" || linked.Metadata[MetaNeedsQuote] != false {
		t.Fatalf("linked deal: value %v currency %s meta %v", linked.Value, linked.Currency, linked.Metadata)
	}
	quote, err := svc.Create(ctx, CreateInput{TenantID: f.tenant, Title: "Web and mobile apps", PipelineID: f.pipe, StageID: f.stage1})
	if err != nil {
		t.Fatal(err)
	}
	if quote.Value != nil || quote.Metadata[MetaNeedsQuote] != true {
		t.Fatalf("unquoted deal: %v %v", quote.Value, quote.Metadata)
	}
	if _, err := svc.Create(ctx, CreateInput{TenantID: f.tenant, Title: "USD deal", PipelineID: f.pipe, StageID: f.stage1, Value: fp(100), Currency: "usd"}); err != nil {
		t.Fatal(err)
	}

	// The user quotes the custom work by hand; the lead's note stays.
	custom := PricingCustom
	upd, err := svc.Update(ctx, f.tenant, quote.ID, UpdateInput{Value: fp(250000), Metadata: map[string]any{MetaPricing: custom}})
	if err != nil {
		t.Fatal(err)
	}
	if *upd.Value != 250000 || upd.Metadata[MetaNeedsQuote] != false || upd.Metadata[MetaPricing] != PricingCustom {
		t.Fatalf("custom quote: %v %v", *upd.Value, upd.Metadata)
	}
	// Changing a linked line's quantity reprices the deal; a typed value does not override lines.
	upd, err = svc.Update(ctx, f.tenant, linked.ID, UpdateInput{Value: fp(1), Metadata: map[string]any{MetaLineItems: []any{map[string]any{"name": "Growth", "unit_price": 4000.0, "quantity": 2.0, "catalog_price": 5000.0}}}})
	if err != nil {
		t.Fatal(err)
	}
	if *upd.Value != 8000 || upd.Metadata["source"] != "lead" {
		t.Fatalf("repriced: %v %v", *upd.Value, upd.Metadata)
	}

	totals, err := svc.StageTotals(ctx, f.tenant, f.pipe, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(totals) != 1 {
		t.Fatalf("totals = %+v", totals)
	}
	got := totals[0]
	if got.StageID != f.stage1 || got.Count != 3 || got.Total != 8000+250000+13000 || got.Currency != "KES" || got.NeedsQuote != 0 {
		t.Fatalf("stage total = %+v", got)
	}
}
