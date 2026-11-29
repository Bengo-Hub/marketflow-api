package adbudget

import (
	"context"
	"database/sql"
	"os"
	"strings"
	"testing"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/google/uuid"
	_ "github.com/jackc/pgx/v5/stdlib"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/serviceconfig"
)

var mins = map[string]float64{Meta: 1, Google: 5, TikTok: 20}

// kes: 1 USD = 129 KES.
func kes(_ context.Context, from, to string) (float64, bool) {
	switch {
	case from == to:
		return 1, true
	case from == "USD" && to == "KES":
		return 129, true
	case from == "KES" && to == "USD":
		return 1.0 / 129, true
	}
	return 0, false
}

func TestOwnerExampleFiveADayCapTen(t *testing.T) {
	ctx := context.Background()
	// USD 5 a day with a cap of USD 10 runs 2 days on Google.
	r := Check(ctx, Input{Platforms: []string{"google"}, Days: 2, DailyBudget: 5, TotalCap: 10, Currency: "USD"}, mins, nil)
	if !r.Fits || r.Total != 10 {
		t.Fatalf("2 days at 5 under a 10 cap must fit: %+v", r)
	}
	// 7 days with a cap of 10 does not: the recommendation is the cap 7 days need.
	r = Check(ctx, Input{Platforms: []string{"google"}, Days: 7, DailyBudget: 5, TotalCap: 10, Currency: "USD"}, mins, nil)
	if r.Fits || r.CapOK || r.RecommendedCap != 35 || r.MinCap != 35 || r.MaxDaysAtCap != 2 {
		t.Fatalf("7 days at 5 over a 10 cap must not fit: %+v", r)
	}
	if !strings.Contains(strings.Join(r.Problems, " "), "USD 35") || !strings.Contains(strings.Join(r.Problems, " "), "2 days") {
		t.Fatalf("the problem names the cap and the days that fit: %v", r.Problems)
	}
	// A daily budget under Google's minimum is refused even without a cap.
	r = Check(ctx, Input{Platforms: []string{"google"}, Days: 7, DailyBudget: 1, Currency: "USD"}, mins, nil)
	if r.Fits || r.DailyOK || r.Platform[0].RecommendedDaily != 5 {
		t.Fatalf("USD 1 a day is under Google's floor: %+v", r)
	}
}

// Several platforms: every one needs its own minimum and the cap must hold them all.
func TestConsolidatedAcrossPlatforms(t *testing.T) {
	ctx := context.Background()
	in := Input{Platforms: []string{"tiktok", "meta", "google", "meta"}, Days: 3, Daily: map[string]float64{"meta": 2, "google": 5, "tiktok": 10}, TotalCap: 100, Currency: "USD"}
	r := Check(ctx, in, mins, nil)
	if r.Fits || len(r.Platform) != 3 || r.Platform[0].Platform != Meta || r.Platform[2].Platform != TikTok {
		t.Fatalf("platforms deduplicated in order, TikTok under its minimum: %+v", r)
	}
	if r.Platform[2].DailyOK || r.Platform[2].RecommendedDaily != 20 || r.MinCap != 78 || r.RecommendedCap != 81 {
		t.Fatalf("TikTok needs 20 a day; min cap (1+5+20)*3=78, recommended (2+5+20)*3=81: %+v", r)
	}
	in.Daily["tiktok"] = 20
	r = Check(ctx, in, mins, nil)
	if !r.Fits || r.Total != 81 {
		t.Fatalf("27 a day for 3 days fits a 100 cap: %+v", r)
	}
	in.TotalCap = 80
	if r = Check(ctx, in, mins, nil); r.Fits || r.MaxDaysAtCap != 3 {
		t.Fatalf("81 is over an 80 cap; the minimums fit 3 days: %+v", r)
	}
}

func TestCurrencyConversionAndMissingRate(t *testing.T) {
	ctx := context.Background()
	r := Check(ctx, Input{Platforms: []string{"google"}, Days: 1, DailyBudget: 600, Currency: "kes"}, mins, kes)
	if r.Currency != "KES" || r.Platform[0].MinDaily != 645 || r.Fits {
		t.Fatalf("USD 5 is KES 645, so KES 600 is under it: %+v", r)
	}
	r = Check(ctx, Input{Platforms: []string{"google"}, Days: 1, DailyBudget: 600, Currency: "EUR"}, mins, kes)
	if !r.RateMissing || !r.Fits || len(r.Notes) != 1 || r.Platform[0].MinDaily != 0 {
		t.Fatalf("no EUR rate: the minimums are not checked and a note says so: %+v", r)
	}
	r = Check(ctx, Input{Platforms: nil, Days: 0, Currency: "USD"}, mins, nil)
	if r.Fits || len(r.Problems) != 2 {
		t.Fatalf("no platform and no days: %+v", r)
	}
}

func TestRateFromKESPer(t *testing.T) {
	rate := RateFromKESPer(func(_ context.Context, cur string) (float64, error) {
		if cur == "USD" {
			return 129, nil
		}
		return 0, os.ErrNotExist
	})
	if r, ok := rate(context.Background(), "USD", "KES"); !ok || r != 129 {
		t.Fatalf("USD to KES: %v %v", r, ok)
	}
	if _, ok := rate(context.Background(), "EUR", "KES"); ok {
		t.Fatal("no EUR rate")
	}
}

// The minimums come from service_config: tenant over platform over fallback, with the older
// TikTok key still read.
func TestMinimumsUSDFromConfig(t *testing.T) {
	if os.Getenv("SKIP_POSTGRES_TESTS") != "" {
		t.Skip("SKIP_POSTGRES_TESTS set")
	}
	sqlDB, err := sql.Open("pgx", "postgres://postgres:postgres@localhost:5432/marketflow?sslmode=disable")
	if err != nil || sqlDB.Ping() != nil {
		t.Skip("local postgres unreachable")
	}
	db := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.Postgres, sqlDB)))
	t.Cleanup(func() { _ = db.Close() })
	ctx := context.Background()
	tid := uuid.New()
	db.Tenant.Create().SetID(tid).SetName("AB " + tid.String()).SetSlug("ab-" + tid.String()).ExecX(ctx)
	t.Cleanup(func() {
		_, _ = db.ServiceConfig.Delete().Where(serviceconfig.TenantID(tid)).Exec(ctx)
		_ = db.Tenant.DeleteOneID(tid).Exec(ctx)
	})
	db.ServiceConfig.Create().SetTenantID(tid).SetConfigKey(Key(Google)).SetConfigValue("7.5").SetConfigType("float").ExecX(ctx)
	db.ServiceConfig.Create().SetTenantID(tid).SetConfigKey(Key(Meta)).SetConfigValue("nonsense").SetConfigType("float").ExecX(ctx)
	db.ServiceConfig.Create().SetTenantID(tid).SetConfigKey(legacyTikTokKey).SetConfigValue("25").SetConfigType("int").ExecX(ctx)
	got := MinimumsUSD(ctx, db, tid)
	if got[Google] != 7.5 {
		t.Fatalf("the tenant's Google minimum wins: %v", got)
	}
	if got[Meta] <= 0 {
		t.Fatalf("an unreadable value falls back: %v", got)
	}
	// The platform row of the new key (cmd/seed) wins over the tenant's legacy key only when
	// it exists; either way TikTok is read from config.
	if got[TikTok] <= 0 {
		t.Fatalf("TikTok minimum: %v", got)
	}
}

// Meta and TikTok are never under KES 300 a day, and a higher live account minimum wins (owner 2026-11-29).
func TestFloorsAndAccountMinimum(t *testing.T) {
	ctx := context.Background()
	kes := func(ctx context.Context, from, to string) (float64, bool) {
		if from == to {
			return 1, true
		}
		if from == "USD" && to == "KES" {
			return 129, true
		}
		if from == "KES" && to == "USD" {
			return 1.0 / 129, true
		}
		return 0, false
	}
	in := Input{Platforms: []string{"meta"}, Days: 1, DailyBudget: 200, Currency: "KES", Floors: map[string]Money{Meta: {300, "KES"}}}
	r := Check(ctx, in, map[string]float64{Meta: 1}, kes)
	if r.Fits || r.Platform[0].MinDaily != 300 {
		t.Fatalf("KES floor: %+v", r.Platform[0])
	}
	in.AccountMin = map[string]Money{Meta: {450, "KES"}}
	r = Check(ctx, in, map[string]float64{Meta: 1}, kes)
	if r.Platform[0].MinDaily != 450 {
		t.Fatalf("live account minimum: %+v", r.Platform[0])
	}
	// In USD the KES 300 floor converts (about USD 2.33, rounded up to 3).
	r = Check(ctx, Input{Platforms: []string{"meta"}, Days: 1, DailyBudget: 2, Currency: "USD", Floors: map[string]Money{Meta: {300, "KES"}}}, map[string]float64{Meta: 1}, kes)
	if r.Platform[0].MinDaily != 3 || r.Fits {
		t.Fatalf("converted floor: %+v", r.Platform[0])
	}
}

func TestParseMoney(t *testing.T) {
	for s, want := range map[string]Money{"300 KES": {300, "KES"}, "KES 300": {300, "KES"}, " 2.5 usd ": {2.5, "USD"}} {
		if got, ok := ParseMoney(s); !ok || got != want {
			t.Errorf("%q: %+v %v", s, got, ok)
		}
	}
	for _, s := range []string{"", "300", "KES", "-1 KES", "300 KENYA"} {
		if _, ok := ParseMoney(s); ok {
			t.Errorf("%q accepted", s)
		}
	}
}
