package marketingos

import (
	"context"
	"reflect"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent/connectedaccount"
	"github.com/bengobox/marketflow-api/internal/ent/providersetting"
)

// The analyst gets this period beside the last one, per source, and nothing of another business.
func TestResults(t *testing.T) {
	db := openDB(t)
	ctx := context.Background()
	tid, other := seedTenant(t, db), seedTenant(t, db)
	t.Cleanup(func() { _, _ = db.ConnectedAccount.Delete().Where(connectedaccount.TenantID(tid)).Exec(ctx) })
	now := time.Now().UTC().Truncate(time.Second)
	const day = 24 * time.Hour
	lead := func(source, status string, age time.Duration) {
		db.Lead.Create().SetTenantID(tid).SetSource(source).SetStatus(status).SetCreatedAt(now.Add(-age)).ExecX(ctx)
	}
	lead("google_ads", "contacted", 2*day)
	lead("google_ads", "new", 3*day)
	lead("website", "new", day)
	lead("google_ads", "lost", 9*day)
	lead("whatsapp", "contacted", 10*day)
	lead("whatsapp", "contacted", 30*day)
	db.Lead.Create().SetTenantID(other).SetSource("website").SetCreatedAt(now.Add(-day)).ExecX(ctx)
	db.Lead.Create().SetTenantID(tid).SetSource("website").SetStatus("converted").SetCreatedAt(now.Add(-40 * day)).SetConvertedAt(now.Add(-day)).ExecX(ctx)
	db.Activity.Create().SetTenantID(tid).SetEntityType("contact").SetEntityID(tid).SetActivityType("order").SetPerformedAt(now.Add(-8 * day)).ExecX(ctx)
	for ext, status := range map[string]string{"a": "active", "b": "active", "c": "revoked"} {
		kind := "meta_page"
		if status == "revoked" {
			kind = "google_ads_customer"
		}
		db.ConnectedAccount.Create().SetTenantID(tid).SetPlatform("meta").SetAccountType(kind).SetExternalID(ext + tid.String()).SetStatus(status).ExecX(ctx)
	}

	for _, id := range []string{tid.String(), other.String()} {
		db.ProviderSetting.Create().SetTenantID(id).SetProviderType("google_calendar").SetProviderName("oauth").SetKey("refresh_token").SetValue("sealed").ExecX(ctx)
	}
	t.Cleanup(func() {
		_, _ = db.ProviderSetting.Delete().Where(providersetting.TenantIDIn(tid.String(), other.String())).Exec(ctx)
	})

	got, err := NewService(db, nil, zap.NewNop()).Results(ctx, tid, 7, now)
	if err != nil {
		t.Fatal(err)
	}
	want := []SourceChange{{"google_ads", Change{2, 1}}, {"website", Change{1, 0}}, {"whatsapp", Change{0, 1}}}
	if got.Leads != (Change{3, 2}) || !reflect.DeepEqual(got.BySource, want) || got.ByStatus["new"] != 2 {
		t.Fatalf("leads: %+v %+v %v", got.Leads, got.BySource, got.ByStatus)
	}
	if got.Converted != (Change{1, 0}) || got.Orders != (Change{0, 1}) || !reflect.DeepEqual(got.Connected, []string{"meta_page", "google_calendar"}) {
		t.Fatalf("converted %+v, orders %+v, connected %v", got.Converted, got.Orders, got.Connected)
	}
}
