package meta

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// A campaign whose budget sits on its ad sets must say whether they share it (Meta error 100,
// subcode 4834011, 2026-12-06); a campaign with its own budget must not.
func TestCreateCampaignStatesBudgetSharing(t *testing.T) {
	f := &fakeGraph{status: 200, body: `{"id":"120"}`}
	c := f.client(t)
	if _, err := c.CreateCampaign(context.Background(), "tok", "42", CampaignInput{Name: "Boost", Objective: "OUTCOME_LEADS", Status: "PAUSED"}); err != nil {
		t.Fatal(err)
	}
	if got := f.form.Get("is_adset_budget_sharing_enabled"); got != "false" {
		t.Fatalf("is_adset_budget_sharing_enabled = %q, want false", got)
	}
	if _, err := c.CreateCampaign(context.Background(), "tok", "42", CampaignInput{Name: "Own", LifetimeBudget: 600}); err != nil {
		t.Fatal(err)
	}
	if f.form.Has("is_adset_budget_sharing_enabled") {
		t.Fatal("a campaign with its own budget was sent the ad set setting")
	}
}

func TestCampaignErrorCarriesMetasReason(t *testing.T) {
	f := &fakeGraph{status: 400, body: `{"error":{"message":"Invalid parameter","code":100,"error_user_title":"Budget","error_user_msg":"Must specify True or False."}}`}
	_, err := f.client(t).CreateCampaign(context.Background(), "tok", "42", CampaignInput{Name: "x"})
	var ge *GraphError
	if !errors.As(err, &ge) || ge.Code != 100 || !strings.Contains(ge.Message, "Must specify True or False.") || strings.Contains(err.Error(), "{") {
		t.Fatalf("got %v", err)
	}
}
