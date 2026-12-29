package adcampaigns

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/google/uuid"
	_ "github.com/jackc/pgx/v5/stdlib"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/auditlog"
	"github.com/bengobox/marketflow-api/internal/ent/campaign"
	"github.com/bengobox/marketflow-api/internal/ent/connectedaccount"
	"github.com/bengobox/marketflow-api/internal/ent/lead"
	"github.com/bengobox/marketflow-api/internal/integrations/google"
	"github.com/bengobox/marketflow-api/internal/integrations/meta"
)

type fakeSource struct {
	platform, accType string
	rows              []Row
	err               error
	toggled           []bool
	ended             int
}

func (f *fakeSource) Platform() string    { return f.platform }
func (f *fakeSource) AccountType() string { return f.accType }
func (f *fakeSource) List(context.Context, *ent.ConnectedAccount, time.Time, time.Time) ([]Row, error) {
	return f.rows, f.err
}
func (f *fakeSource) Days(context.Context, *ent.ConnectedAccount, string, time.Time, time.Time) ([]Day, error) {
	return []Day{{Date: "2026-11-28", Impressions: 5}}, nil
}
func (f *fakeSource) SetActive(_ context.Context, _ *ent.ConnectedAccount, _ string, active bool) error {
	f.toggled = append(f.toggled, active)
	return nil
}
func (f *fakeSource) End(context.Context, *ent.ConnectedAccount, string) error {
	f.ended++
	return nil
}

// A login Meta ended says what to do; any other refusal keeps its own words.
func TestReadErrorNamesAnEndedLogin(t *testing.T) {
	ended := fmt.Errorf("meta campaigns: %w", &meta.GraphError{Code: 190})
	if got := readError(ended); got != meta.LoginEndedText {
		t.Fatalf("ended login: %q", got)
	}
	if got := readError(fmt.Errorf("google: %w", &google.AdsError{Status: 401, Message: "Request had invalid authentication credentials."})); got != google.ErrSignInEnded.Error() {
		t.Fatalf("Google's ended sign-in: %q", got)
	}
	if got := readError(errors.New("token expired")); got != "token expired" {
		t.Fatalf("other error: %q", got)
	}
}

// Platform rows merge with the MarketFlow record that launched them (one row, with its leads);
// records on no platform yet are listed too; one failing account never empties the list.
func TestListMergesAndSurvivesAFailingAccount(t *testing.T) {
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
	db.Tenant.Create().SetID(tid).SetName("AC " + tid.String()).SetSlug("ac-" + tid.String()).
		SetMetadata(map[string]any{"website": "https://shop.example.com"}).ExecX(ctx)
	t.Cleanup(func() {
		_, _ = db.Lead.Delete().Where(lead.TenantID(tid)).Exec(ctx)
		_, _ = db.Campaign.Delete().Where(campaign.TenantID(tid)).Exec(ctx)
		_, _ = db.ConnectedAccount.Delete().Where(connectedaccount.TenantID(tid)).Exec(ctx)
		_ = db.Tenant.DeleteOneID(tid).Exec(ctx)
	})
	gAcc := db.ConnectedAccount.Create().SetTenantID(tid).SetPlatform("google").SetAccountType("google_ads_customer").
		SetExternalID("2018958413").SetDisplayName("Shop").SetStatus("active").SaveX(ctx)
	db.ConnectedAccount.Create().SetTenantID(tid).SetPlatform("meta").SetAccountType("meta_ad_account").
		SetExternalID("act_1").SetDisplayName("Shop Meta").SetStatus("active").ExecX(ctx)
	launched := db.Campaign.Create().SetTenantID(tid).SetName("Run ads").SetPlatform("google").SetStatus("active").
		SetMetadata(map[string]any{"google": map[string]any{"campaign_resource": "customers/2018958413/campaigns/111"}}).SaveX(ctx)
	db.Campaign.Create().SetTenantID(tid).SetName("Draft idea").SetPlatform("manual").SetStatus("draft").ExecX(ctx)
	db.Lead.Create().SetTenantID(tid).SetFirstName("L").SetSource("ad").SetCampaignID(launched.ID).ExecX(ctx)

	g := &fakeSource{platform: Google, accType: "google_ads_customer", rows: []Row{
		{Platform: Google, ExternalID: "111", Name: "Run ads", Status: StatusActive, Spend: 5},
		{Platform: Google, ExternalID: "222", Name: "Made in Google", Status: StatusPaused, CanToggle: true},
	}}
	m := &fakeSource{platform: Meta, accType: "meta_ad_account", err: errors.New("token expired")}
	svc := NewWithSources(db, nil, zap.NewNop(), g, m)

	res, err := svc.List(ctx, tid, 30, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Data) != 3 || len(res.Platforms) != 2 {
		t.Fatalf("rows=%d platforms=%v", len(res.Data), res.Platforms)
	}
	byName := map[string]Row{}
	for _, r := range res.Data {
		byName[r.Name] = r
	}
	if r := byName["Run ads"]; !r.MadeInMF || r.Leads != 1 || r.CampaignID == nil || *r.CampaignID != launched.ID ||
		r.ViewURL == "" || r.Key != "google:"+gAcc.ID.String()+":111" {
		t.Fatalf("launched row = %+v", r)
	}
	if r := byName["Made in Google"]; r.MadeInMF || r.Status != StatusPaused {
		t.Fatalf("outside row = %+v", r)
	}
	if r := byName["Draft idea"]; r.Platform != MarketFlow || r.Status != StatusDraft {
		t.Fatalf("draft row = %+v", r)
	}
	failed := false
	for _, s := range res.Sources {
		if s.Platform == Meta && s.Error != "" {
			failed = true
		}
	}
	if !failed {
		t.Fatalf("the failing account must be reported: %+v", res.Sources)
	}

	// The page of a campaign on that account gives the reason, never "not found".
	mAcc := db.ConnectedAccount.Query().Where(connectedaccount.TenantID(tid), connectedaccount.AccountType("meta_ad_account")).OnlyX(ctx)
	var unread *UnreadableError
	if _, err := svc.Get(ctx, tid, Meta, mAcc.ID.String(), "9", 30); !errors.As(err, &unread) || unread.Reason != "token expired" {
		t.Fatalf("unreadable account: %v", err)
	}
	if _, err := svc.Get(ctx, tid, Google, gAcc.ID.String(), "999", 30); !errors.Is(err, ErrNoAccount) {
		t.Fatalf("unknown campaign on a readable account: %v", err)
	}

	// Pausing keeps MarketFlow's record in step.
	if err := svc.SetActive(ctx, tid, Google, gAcc.ID.String(), "111", false); err != nil {
		t.Fatal(err)
	}
	if got := db.Campaign.GetX(ctx, launched.ID); got.Status != "paused" || len(g.toggled) != 1 {
		t.Fatalf("status %s toggled %v", got.Status, g.toggled)
	}
	if err := svc.SetActive(ctx, tid, Google, uuid.NewString(), "111", true); !errors.Is(err, ErrNoAccount) {
		t.Fatalf("another account: %v", err)
	}

	// Ending it (item 25) completes MarketFlow's record, frees its videos and is audit logged.
	t.Cleanup(func() { _, _ = db.AuditLog.Delete().Where(auditlog.TenantID(tid)).Exec(ctx) })
	if err := svc.End(ctx, tid, Google, gAcc.ID.String(), "111", "Run ads", "owner@shop.example", false); err != nil {
		t.Fatal(err)
	}
	got := db.Campaign.GetX(ctx, launched.ID)
	if got.Status != StatusCompleted || g.ended != 1 || got.Metadata["ended_by"] != "owner@shop.example" || got.EndDate == nil {
		t.Fatalf("ended: status %s ended %d meta %v", got.Status, g.ended, got.Metadata)
	}
	if n := db.AuditLog.Query().Where(auditlog.TenantID(tid), auditlog.EventEQ(EventEnded)).CountX(ctx); n != 1 {
		t.Fatalf("audit rows = %d", n)
	}
	if err := svc.End(ctx, tid, Meta, uuid.NewString(), "1", "", "", false); !errors.Is(err, ErrNoAccount) {
		t.Fatalf("unknown account: %v", err)
	}
}

func TestStatusMaps(t *testing.T) {
	cases := map[string]string{
		googleStatus("ENABLED", "NOT_ELIGIBLE"):                         StatusNotDelivering,
		googleStatus("PAUSED", ""):                                      StatusPaused,
		googleStatus("REMOVED", ""):                                     StatusRemoved,
		googleStatus("ENABLED", "ELIGIBLE"):                             StatusActive,
		metaStatus(meta.AccountCampaign{EffectiveStatus: "IN_PROCESS"}): StatusInReview,
		localStatus("launching"):                                        StatusInReview,
	}
	for got, want := range cases {
		if got != want {
			t.Errorf("got %s want %s", got, want)
		}
	}
}
