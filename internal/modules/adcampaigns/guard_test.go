package adcampaigns

import (
	"context"
	"testing"

	"go.uber.org/zap"
)

// Only accounts with a hold are read, campaigns near their limit come apart, and a business that
// switched the guard off is left out.
func TestGuardListsTheHolds(t *testing.T) {
	db, tid := budgetDB(t)
	ctx := context.Background()
	account := func(external string, meta map[string]any) string {
		return db.ConnectedAccount.Create().SetTenantID(tid).SetPlatform("google").SetAccountType("google_ads_customer").
			SetExternalID(external).SetDisplayName("Shop").SetStatus("active").SetMetadata(meta).SaveX(ctx).ID.String()
	}
	account("none-"+tid.String(), map[string]any{"currency": "USD"})
	id := account("some-"+tid.String(), map[string]any{
		holdKey("1"): map[string]any{"cap": 50, "near": true},
		holdKey("2"): map[string]any{"cap": 90},
		holdKey("3"): nil,
	})
	svc := NewWithSources(db, nil, zap.NewNop(), &budgetFake{fakeSource: fakeSource{platform: Google, accType: "google_ads_customer"}})
	g := &Guard{Svc: svc, Logger: zap.NewNop()}
	mine := func(list []heldCampaign) (out []string) {
		for _, c := range list {
			if c.acc.TenantID == tid {
				if c.acc.ID.String() != id {
					t.Errorf("an account without a hold was listed: %s", c.ext)
				}
				out = append(out, c.ext)
			}
		}
		return out
	}
	near, rest, err := g.held(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if n, r := mine(near), mine(rest); len(n) != 1 || n[0] != "1" || len(r) != 1 || r[0] != "2" {
		t.Errorf("near %v, rest %v", n, r)
	}
	db.ServiceConfig.Create().SetTenantID(tid).SetConfigKey(KeyGuard).SetConfigValue("off").ExecX(ctx)
	near, rest, err = g.held(ctx)
	if err != nil || len(mine(near))+len(mine(rest)) != 0 {
		t.Errorf("the guard is off for this business: %v %v %v", mine(near), mine(rest), err)
	}
}
