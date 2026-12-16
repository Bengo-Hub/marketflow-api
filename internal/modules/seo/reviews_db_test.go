package seo

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/google/uuid"
	_ "github.com/jackc/pgx/v5/stdlib"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/testimonial"
	"github.com/bengobox/marketflow-api/internal/integrations/gbp"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
)

const testSEOPostgresDSN = "postgres://postgres:postgres@localhost:5432/marketflow?sslmode=disable"

type fakeDrafter struct{ n int }

func (d *fakeDrafter) Draft(ctx context.Context, tid uuid.UUID, rv gbp.Review) (string, error) {
	d.n++
	return "Thank you " + firstName(rv.AuthorName), nil
}

// A daily read stores each review once, links the one matching contact, drafts the replies, sends
// 4 and 5 stars by themselves when the plan and the tenant allow it, opens a follow-up for a low
// rating, leaves a review already answered on Google alone, and stops when Google has not
// granted access.
func TestReviewSync(t *testing.T) {
	if os.Getenv("SKIP_POSTGRES_TESTS") != "" {
		t.Skip("SKIP_POSTGRES_TESTS set")
	}
	sqlDB, err := sql.Open("pgx", testSEOPostgresDSN)
	if err != nil {
		t.Skipf("local postgres unavailable: %v", err)
	}
	if err := sqlDB.Ping(); err != nil {
		_ = sqlDB.Close()
		t.Skipf("local postgres unreachable: %v", err)
	}
	defer sqlDB.Close()
	db := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.Postgres, sqlDB)))
	defer db.Close()
	ctx := context.Background()

	sfx := uuid.NewString()[:8]
	tid := uuid.New()
	db.Tenant.Create().SetID(tid).SetName("rv-" + sfx).SetSlug("rv-" + sfx).ExecX(ctx)
	cid := db.Contact.Create().SetTenantID(tid).SetFirstName("Amina").SetLastName("Wanjiru").
		SetEmail("amina-" + sfx + "@example.com").SaveX(ctx).ID
	acc := db.ConnectedAccount.Create().SetTenantID(tid).SetPlatform("google").SetAccountType(AccountBusinessProfile).
		SetExternalID("accounts/1/locations/" + sfx).SaveX(ctx)
	if err := svcconfig.SetTenant(ctx, db, tid, KeyAutoReply, "on", "test"); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	f := &fakeGBP{reviews: []gbp.Review{
		{ID: "r5-" + sfx, Stars: 5, Text: "Huduma nzuri sana", AuthorName: "amina wanjiru", CreateTime: now, UpdateTime: now},
		{ID: "r2-" + sfx, Stars: 2, Text: "Late delivery", AuthorName: "Otieno", CreateTime: now, UpdateTime: now},
		{ID: "r4-" + sfx, Stars: 4, AuthorName: "Jane", CreateTime: now, UpdateTime: now, Reply: &gbp.Reply{Comment: "Thanks"}},
	}}
	d := &fakeDrafter{}
	var follows []string
	svc := &Reviews{DB: db, GBP: f, Drafter: d, HasFeature: func(context.Context, string, string) bool { return true },
		FollowUp: func(ctx context.Context, t uuid.UUID, et string, eid uuid.UUID, title, desc string) (uuid.UUID, error) {
			follows = append(follows, et)
			return uuid.New(), nil
		}}
	res, err := svc.SyncTenant(ctx, acc)
	if err != nil {
		t.Fatal(err)
	}
	if res.New != 3 || res.Drafted != 2 || res.AutoSent != 1 || res.FollowUps != 1 || len(follows) != 1 || follows[0] != "google_review" {
		t.Fatalf("%+v follows %v", res, follows)
	}
	if f.replied["r5-"+sfx] != "Thank you amina" || f.replied["r2-"+sfx] != "" {
		t.Fatalf("replies %v", f.replied)
	}
	rows := db.Testimonial.Query().Where(testimonial.TenantID(tid), testimonial.SourceEQ(SourceGoogle)).AllX(ctx)
	by := map[int]*ent.Testimonial{}
	for _, r := range rows {
		by[r.Rating] = r
		if r.IsPublished || r.Status != "pending" {
			t.Fatalf("a review must wait for the business: %+v", r)
		}
	}
	if replyOf(by[5]).Status != ReplySent || metaString(by[5], metaContactID) != cid.String() {
		t.Fatalf("5 star %+v", by[5].Metadata)
	}
	if replyOf(by[2]).Status != ReplyDraft || metaString(by[2], metaFollowUpID) == "" || metaString(by[2], metaContactID) != "" {
		t.Fatalf("2 star %+v", by[2].Metadata)
	}
	if replyOf(by[4]).Status != ReplyOnGoogle || by[4].Body != "★★★★☆" {
		t.Fatalf("4 star %+v %q", by[4].Metadata, by[4].Body)
	}

	// The same reviews again: no new rows, drafts or follow-ups.
	acc = db.ConnectedAccount.GetX(ctx, acc.ID)
	res, err = svc.SyncTenant(ctx, acc)
	if err != nil || res.New != 0 || res.Drafted != 0 || len(follows) != 1 || d.n != 2 {
		t.Fatalf("second run %+v %v", res, err)
	}

	// Inside the 25 days a review Google did not list is not missing: the daily read is partial.
	all := f.reviews
	f.reviews = all[:2]
	count := func() int {
		return db.Testimonial.Query().Where(testimonial.TenantID(tid), testimonial.SourceEQ(SourceGoogle)).CountX(ctx)
	}
	run := func(at time.Time) SyncResult {
		t.Helper()
		svc.Now = func() time.Time { return at }
		r, err := svc.SyncTenant(ctx, db.ConnectedAccount.GetX(ctx, acc.ID))
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	if r := run(now.Add(10 * 24 * time.Hour)); r.Removed != 0 || count() != 3 {
		t.Fatalf("partial read removed a review: %+v", r)
	}
	// A whole read is due: the stored words are read again, an old review never stored stays out,
	// and the missing one is only marked. The same day removes nothing.
	due := now.Add(26 * 24 * time.Hour)
	f.reviews = append([]gbp.Review{{ID: "old-" + sfx, Stars: 1, Text: "Years ago", AuthorName: "Old", UpdateTime: now.AddDate(-2, 0, 0)}}, all[:2]...)
	if r := run(due); r.Refreshed != 2 || r.New != 0 || r.Removed != 0 || count() != 3 || len(follows) != 1 {
		t.Fatalf("first whole read %+v", r)
	}
	if r := run(due.Add(time.Hour)); r.Removed != 0 || count() != 3 {
		t.Fatalf("removed too soon %+v", r)
	}
	// Google counts more reviews than it returned: nothing is removed on that answer.
	f.total = 9
	if r := run(due.Add(24 * time.Hour)); r.Removed != 0 || count() != 3 {
		t.Fatalf("removed on a short answer %+v", r)
	}
	// It came back: the mark goes, and the next read that misses it starts over.
	f.total, f.reviews = 0, all
	run(due.Add(25 * time.Hour))
	if got := db.Testimonial.GetX(ctx, by[4].ID); metaString(got, metaMissingFrom) != "" {
		t.Fatalf("still marked %+v", got.Metadata)
	}
	next := due.Add(27 * 24 * time.Hour)
	f.reviews = all[:2]
	if r := run(next); r.Removed != 0 || count() != 3 {
		t.Fatalf("first miss %+v", r)
	}
	if r := run(next.Add(24 * time.Hour)); r.Removed != 1 || count() != 2 {
		t.Fatalf("second miss %+v", r)
	}
	if fullReadDue(db.ConnectedAccount.GetX(ctx, acc.ID), next.Add(48*time.Hour)) {
		t.Fatal("the whole read is done until the next 25 days")
	}

	// Google has not granted access: the run stops with ErrWaitingGoogle.
	f.err = &gbp.Error{HTTPStatus: 503, Code: "gbp_not_approved"}
	if _, err := svc.SyncTenant(ctx, acc); !errors.Is(err, ErrWaitingGoogle) {
		t.Fatalf("waiting: %v", err)
	}
	// A refused send keeps the reply and its reason.
	f.err, f.replyErr = nil, &gbp.Error{HTTPStatus: 503, Code: "gbp_not_approved"}
	row, err := svc.Send(ctx, by[2], "Sorry for the delay", "user")
	if !errors.Is(err, ErrWaitingGoogle) || replyOf(row).Status != ReplyFailed || replyOf(row).Draft != "Sorry for the delay" {
		t.Fatalf("send refused: %v %+v", err, replyOf(row))
	}
}
