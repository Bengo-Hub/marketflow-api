package adcampaigns

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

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
	deleted, asked    int
}

func (f *endSource) Delete(context.Context, *ent.ConnectedAccount, string) error {
	f.asked++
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

// endDB is the local database with a tenant of its own.
func endDB(t *testing.T) (*ent.Client, uuid.UUID) {
	t.Helper()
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
	return db, tid
}

// A delete is reported as a delete only when the platform did it. On 2026-12-27 Meta refused 21
// deletes and MarketFlow logged every one as done and removed its own record.
func TestEndTellsWhatThePlatformDid(t *testing.T) {
	db, tid := endDB(t)
	ctx := context.Background()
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
	idle := &refusedError{why: errors.New("Meta says no"), idle: true}
	asks := func() map[string]Ask { return asksOf(db.ConnectedAccount.GetX(ctx, acc.ID)) }

	for _, tc := range []struct {
		name              string
		purge             bool
		deleteErr, endErr error
		kept              string // KeptError status, "-" for a KeptError without one, "" for none
		asked             bool   // the delete stays open for the worker
		toggled           int    // pauses sent to the platform
		fails             bool   // another error comes back
		record            string
		event             string
	}{
		{name: "deleted", purge: true, record: "gone", event: EventDeleted},
		{name: "refused while running, paused", purge: true, deleteErr: no, kept: StatusPaused, asked: true, toggled: 1, record: "paused", event: EventDeleteRefused},
		{name: "refused while paused, left alone", purge: true, deleteErr: idle, kept: StatusPaused, asked: true, record: "active", event: EventDeleteRefused},
		{name: "asked to wait", purge: true, deleteErr: meta.ErrTooSoon, kept: "-", asked: true, record: "active", event: EventDeleteRefused},
		{name: "ended", record: StatusCompleted, event: EventEnded},
		{name: "end refused, paused", endErr: no, kept: StatusPaused, toggled: 1, record: "paused", event: EventDeleteRefused},
		{name: "needs connecting again", purge: true, deleteErr: errors.New("this Meta ad account needs connecting again"), fails: true, record: "active"},
	} {
		ext := uuid.NewString()
		id := record(ext)
		m := &endSource{fakeSource: fakeSource{platform: Meta, accType: "meta_ad_account"}, deleteErr: tc.deleteErr, endErr: tc.endErr}
		before := logged(tc.event)
		err := NewWithSources(db, nil, zap.NewNop(), m).End(ctx, tid, Meta, acc.ID.String(), ext, "Boost", "owner@shop.example", tc.purge)
		var kept *KeptError
		switch {
		case tc.kept != "":
			if !errors.As(err, &kept) || kept.Status != strings.Trim(tc.kept, "-") || kept.Asked != tc.asked || !strings.Contains(kept.Error(), "Meta said: Meta ") {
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
		if len(m.toggled) != tc.toggled {
			t.Errorf("%s: paused %d times, want %d", tc.name, len(m.toggled), tc.toggled)
		}
		if _, open := asks()[ext]; open != tc.asked {
			t.Errorf("%s: open delete %v, want %v", tc.name, open, tc.asked)
		}
	}
}

// An open delete is hidden from the list, asked again by the worker with growing pauses, and closed
// when the platform did it, when it is switched on again, or after the last try.
func TestOpenDeletesAreFinishedLater(t *testing.T) {
	db, tid := endDB(t)
	ctx := context.Background()
	acc := db.ConnectedAccount.Create().SetTenantID(tid).SetPlatform("meta").SetAccountType("meta_ad_account").
		SetExternalID("act_1").SetDisplayName("Shop Meta").SetStatus("active").SaveX(ctx)
	src := &endSource{fakeSource: fakeSource{platform: Meta, accType: "meta_ad_account"},
		deleteErr: &refusedError{why: errors.New("Meta says no"), idle: true}}
	row := func(status string) {
		src.rows = []Row{{Platform: Meta, ExternalID: "77", Name: "Old post", Status: status, CanToggle: true}}
	}
	row(StatusPaused)
	svc := NewWithSources(db, nil, zap.NewNop(), src)
	now := time.Now()
	svc.now = func() time.Time { return now }
	g := &Guard{Svc: svc, Logger: zap.NewNop()}
	ask := func() (Ask, bool) { a, ok := asksOf(db.ConnectedAccount.GetX(ctx, acc.ID))["77"]; return a, ok }
	remove := func() error {
		return svc.End(ctx, tid, Meta, acc.ID.String(), "77", "Old post", "owner@shop.example", true)
	}
	listed := func() Row {
		res, err := svc.List(ctx, tid, 30, false)
		if err != nil || len(res.Data) != 1 {
			t.Fatalf("list: %+v %v", res, err)
		}
		return res.Data[0]
	}

	var kept *KeptError
	if err := remove(); !errors.As(err, &kept) || !kept.Asked {
		t.Fatalf("refused: %v", err)
	}
	if r := listed(); r.Status != StatusDeleting || r.CanToggle || !strings.Contains(r.StatusReasons[0], "asks again") {
		t.Fatalf("listed as %+v", r)
	}
	// Pressing delete again uses up no try.
	_ = remove()
	if a, _ := ask(); a.Tries != 1 || a.By != "owner@shop.example" || a.Name != "Old post" {
		t.Fatalf("ask %+v", a)
	}
	// Not due yet: the platform is left alone.
	tries := src.asked
	if g.finishDeletes(ctx); src.asked != tries {
		t.Fatal("asked before its time")
	}
	// Every try fails: the pauses grow and it stops.
	for i := range askWaits {
		a, _ := ask()
		if a.NextAt == "" {
			t.Fatalf("stopped after %d tries", i+1)
		}
		now = now.Add(askWaits[i] + askWaits[i]/10 + 2*time.Second)
		g.finishDeletes(ctx)
	}
	if a, _ := ask(); a.NextAt != "" || a.Tries != len(askWaits)+1 {
		t.Fatalf("still asking: %+v", a)
	}
	if r := listed(); !strings.Contains(r.StatusReasons[0], "delete it there") {
		t.Fatalf("the owner is not told what to do: %v", r.StatusReasons)
	}
	tries, now = src.asked, now.AddDate(0, 0, 9)
	if g.finishDeletes(ctx); src.asked != tries {
		t.Fatal("asked after the last try")
	}

	// A new delete starts afresh and the worker finishes it.
	_ = remove()
	src.deleteErr, now = nil, now.Add(5*time.Minute)
	g.finishDeletes(ctx)
	if _, open := ask(); open || src.deleted != 1 {
		t.Fatalf("open %v, deleted %d", open, src.deleted)
	}

	// Switched on again on the platform: the delete is dropped, the campaign lives.
	src.deleteErr = &refusedError{why: errors.New("Meta says no"), idle: true}
	_ = remove()
	row(StatusActive)
	if r := listed(); r.Status != StatusActive {
		t.Fatalf("a campaign that spends must show as it is: %s", r.Status)
	}
	src.deleteErr, now = nil, now.Add(5*time.Minute)
	g.finishDeletes(ctx)
	if _, open := ask(); open || src.deleted != 1 {
		t.Fatalf("a running campaign was deleted: open %v, deleted %d", open, src.deleted)
	}

	// Switched on in MarketFlow: the same.
	row(StatusPaused)
	src.deleteErr = &refusedError{why: errors.New("Meta says no"), idle: true}
	_ = remove()
	if err := svc.SetActive(ctx, tid, Meta, acc.ID.String(), "77", true); err != nil {
		t.Fatal(err)
	}
	if _, open := ask(); open {
		t.Fatal("resumed, but still to be deleted")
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
