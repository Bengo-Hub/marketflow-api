package adcampaigns

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"strings"
	"testing"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/auditlog"
	"github.com/bengobox/marketflow-api/internal/ent/campaign"
	"github.com/bengobox/marketflow-api/internal/ent/connectedaccount"
	"github.com/bengobox/marketflow-api/internal/integrations/meta"
)

// endSource is a platform whose delete and end can refuse or fail.
type endSource struct {
	fakeSource
	deleteErr, endErr error
	deleted           int
}

func (f *endSource) Delete(context.Context, *ent.ConnectedAccount, string) error {
	if f.deleteErr == nil {
		f.deleted++
	}
	return f.deleteErr
}

func (f *endSource) End(context.Context, *ent.ConnectedAccount, string) error {
	if f.endErr == nil {
		f.ended++
	}
	return f.endErr
}

// A delete is reported as a delete only when the platform did it. On 2026-12-27 Meta refused 21
// deletes and MarketFlow logged every one as done and removed its own record.
func TestEndTellsWhatThePlatformDid(t *testing.T) {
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
	db.Tenant.Create().SetID(tid).SetName("DC " + tid.String()).SetSlug("dc-" + tid.String()).ExecX(ctx)
	t.Cleanup(func() {
		_, _ = db.AuditLog.Delete().Where(auditlog.TenantID(tid)).Exec(ctx)
		_, _ = db.Campaign.Delete().Where(campaign.TenantID(tid)).Exec(ctx)
		_, _ = db.ConnectedAccount.Delete().Where(connectedaccount.TenantID(tid)).Exec(ctx)
		_ = db.Tenant.DeleteOneID(tid).Exec(ctx)
	})
	acc := db.ConnectedAccount.Create().SetTenantID(tid).SetPlatform("meta").SetAccountType("meta_ad_account").
		SetExternalID("act_1").SetDisplayName("Shop Meta").SetStatus("active").SaveX(ctx)
	record := func(ext string) uuid.UUID {
		return db.Campaign.Create().SetTenantID(tid).SetName("Boost " + ext).SetPlatform("meta").SetStatus("active").SetMetaCampaignID(ext).SaveX(ctx).ID
	}
	status := func(id uuid.UUID) string {
		c, err := db.Campaign.Get(ctx, id)
		if err != nil {
			return "gone"
		}
		return c.Status
	}
	logged := func(event string) int {
		return db.AuditLog.Query().Where(auditlog.TenantID(tid), auditlog.EventEQ(event)).CountX(ctx)
	}
	no := &refusedError{why: errors.New("Meta says no")}

	for _, tc := range []struct {
		name              string
		purge             bool
		deleteErr, endErr error
		kept              string // KeptError status, "" for none
		fails             bool   // another error comes back
		record            string
		event             string
	}{
		{name: "deleted", purge: true, record: "gone", event: EventDeleted},
		{name: "refused, archived", purge: true, deleteErr: no, kept: StatusArchived, record: "gone", event: EventDeleteRefused},
		{name: "refused twice, paused", purge: true, deleteErr: no, endErr: no, kept: StatusPaused, record: "paused", event: EventDeleteRefused},
		{name: "ended", record: StatusCompleted, event: EventEnded},
		{name: "end refused, paused", endErr: no, kept: StatusPaused, record: "paused", event: EventDeleteRefused},
		{name: "no answer", purge: true, deleteErr: errors.New("timeout"), fails: true, record: "active"},
	} {
		ext := uuid.NewString()
		id := record(ext)
		m := &endSource{fakeSource: fakeSource{platform: Meta, accType: "meta_ad_account"}, deleteErr: tc.deleteErr, endErr: tc.endErr}
		before := logged(tc.event)
		err := NewWithSources(db, nil, zap.NewNop(), m).End(ctx, tid, Meta, acc.ID.String(), ext, "Boost", "owner@shop.example", tc.purge)
		var kept *KeptError
		switch {
		case tc.kept != "":
			if !errors.As(err, &kept) || kept.Status != tc.kept || !strings.Contains(kept.Error(), "Meta says no") {
				t.Errorf("%s: %v", tc.name, err)
			}
		case tc.fails:
			if err == nil || errors.As(err, &kept) || len(m.toggled) != 0 {
				t.Errorf("%s: err %v toggled %v", tc.name, err, m.toggled)
			}
		case err != nil:
			t.Errorf("%s: %v", tc.name, err)
		}
		if got := status(id); got != tc.record {
			t.Errorf("%s: record is %s, want %s", tc.name, got, tc.record)
		}
		if tc.event != "" && logged(tc.event) != before+1 {
			t.Errorf("%s: %s was not logged once", tc.name, tc.event)
		}
	}
}

func TestCheckGone(t *testing.T) {
	refused := errors.New("not allowed")
	st := func(s string, err error) func() (string, error) { return func() (string, error) { return s, err } }
	var no *refusedError
	if err := checkGone(refused, "REMOVED", st("REMOVED", nil)); err != nil {
		t.Errorf("already removed there counts as done: %v", err)
	}
	if err := checkGone(nil, "DELETE", st("ENABLE", nil)); !errors.As(err, &no) {
		t.Errorf("accepted but still there: %v", err)
	}
	if err := checkGone(refused, "DELETE", st("DISABLE", nil)); !errors.As(err, &no) || err.Error() != "not allowed" {
		t.Errorf("the platform's words: %v", err)
	}
	if err := checkGone(refused, "DELETE", st("", errors.New("timeout"))); errors.As(err, &no) || err == nil {
		t.Errorf("no answer is not a refusal: %v", err)
	}
	if err := checkGone(nil, "DELETE", st("", errors.New("timeout"))); err != nil {
		t.Errorf("accepted and only the check failed: %v", err)
	}
}

func TestMetaRefusal(t *testing.T) {
	var no *refusedError
	if err := metaRefusal(&meta.StillThereError{Status: "PAUSED"}); !errors.As(err, &no) {
		t.Errorf("still there is a refusal: %v", err)
	}
	if err := metaRefusal(errors.New("timeout")); errors.As(err, &no) || err == nil {
		t.Errorf("no answer is not a refusal: %v", err)
	}
	if metaRefusal(nil) != nil {
		t.Error("nil stays nil")
	}
}
