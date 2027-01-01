package videoshare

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
	"entgo.io/ent/dialect/sql/schema"
	"github.com/google/uuid"
	_ "github.com/jackc/pgx/v5/stdlib"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/auditlog"
	"github.com/bengobox/marketflow-api/internal/ent/creativeasset"
	"github.com/bengobox/marketflow-api/internal/ent/creativebrief"
	"github.com/bengobox/marketflow-api/internal/ent/creativeshare"
	"github.com/bengobox/marketflow-api/internal/ent/creativeversion"
	"github.com/bengobox/marketflow-api/internal/ent/marketflowrole"
	"github.com/bengobox/marketflow-api/internal/ent/marketflowuser"
	"github.com/bengobox/marketflow-api/internal/ent/migrate"
	"github.com/bengobox/marketflow-api/internal/ent/publishjob"
	"github.com/bengobox/marketflow-api/internal/ent/serviceconfig"
	"github.com/bengobox/marketflow-api/internal/ent/tenant"
	"github.com/bengobox/marketflow-api/internal/ent/userroleassignment"
	"github.com/bengobox/marketflow-api/internal/notifications"
)

const testDSN = "postgres://postgres:postgres@localhost:5432/marketflow?sslmode=disable"

func openDB(t *testing.T) *ent.Client {
	t.Helper()
	if os.Getenv("SKIP_POSTGRES_TESTS") != "" {
		t.Skip("SKIP_POSTGRES_TESTS set")
	}
	sqlDB, err := sql.Open("pgx", testDSN)
	if err != nil || sqlDB.Ping() != nil {
		t.Skip("local postgres unreachable")
	}
	db := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.Postgres, sqlDB)))
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Schema.Create(context.Background(), schema.WithDir(migrate.Dir)); err != nil {
		t.Fatalf("schema create: %v", err)
	}
	return db
}

// newBusiness makes a tenant with a fresh slug and removes everything it owned afterwards.
func newBusiness(t *testing.T, db *ent.Client, name string) *ent.Tenant {
	t.Helper()
	ctx := context.Background()
	id := uuid.New()
	slug := strings.ToLower(name) + "-" + id.String()[:8]
	tn, err := db.Tenant.Create().SetID(id).SetName(name).SetSlug(slug).Save(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = db.CreativeShare.Delete().Where(creativeshare.Or(creativeshare.SourceTenantID(id), creativeshare.TargetTenantID(id))).Exec(ctx)
		_, _ = db.PublishJob.Delete().Where(publishjob.TenantID(id)).Exec(ctx)
		_, _ = db.CreativeAsset.Delete().Where(creativeasset.TenantID(id)).Exec(ctx)
		_, _ = db.CreativeVersion.Delete().Where(creativeversion.TenantID(id)).Exec(ctx)
		_, _ = db.CreativeBrief.Delete().Where(creativebrief.TenantID(id)).Exec(ctx)
		_, _ = db.AuditLog.Delete().Where(auditlog.TenantID(id)).Exec(ctx)
		_, _ = db.ServiceConfig.Delete().Where(serviceconfig.TenantID(id)).Exec(ctx)
		_, _ = db.Tenant.Delete().Where(tenant.ID(id)).Exec(ctx)
	})
	return tn
}

// approvedVideo makes an approved video ad with its file.
func approvedVideo(t *testing.T, db *ent.Client, tid uuid.UUID) (*ent.CreativeVersion, *ent.CreativeAsset) {
	t.Helper()
	ctx := context.Background()
	b := db.CreativeBrief.Create().SetTenantID(tid).SetTitle("Shea butter launch").SaveX(ctx)
	v := db.CreativeVersion.Create().SetTenantID(tid).SetBriefID(b.ID).SetVersionNo(1).SetKind("video_ad").
		SetFormat("1080x1920").SetStatus("approved").SetApprovedAt(time.Now()).
		SetCopy(map[string]any{"headline": "Soft skin all day"}).SaveX(ctx)
	a := db.CreativeAsset.Create().SetTenantID(tid).SetVersionID(v.ID).SetKind("video").
		SetStorageKey("k/" + v.ID.String() + ".mp4").SetURL("https://media.example.com/" + v.ID.String() + ".mp4").
		SetBytes(1000).SetDurationMs(15000).SaveX(ctx)
	return v, a
}

// withAdmin gives the business an active MarketFlow admin to email.
func withAdmin(t *testing.T, db *ent.Client, tid uuid.UUID, email string) {
	t.Helper()
	ctx := context.Background()
	u := db.MarketflowUser.Create().SetTenantID(tid).SetAuthServiceUserID(uuid.New()).SetEmail(email).SetStatus("active").SaveX(ctx)
	r := db.MarketflowRole.Create().SetTenantID(tid).SetRoleCode("marketflow_admin").SetName("Admin").SaveX(ctx)
	db.UserRoleAssignment.Create().SetTenantID(tid).SetUserID(u.ID).SetRoleID(r.ID).SetAssignedBy(u.ID).SaveX(ctx)
	t.Cleanup(func() {
		_, _ = db.UserRoleAssignment.Delete().Where(userroleassignment.TenantID(tid)).Exec(ctx)
		_, _ = db.MarketflowRole.Delete().Where(marketflowrole.TenantID(tid)).Exec(ctx)
		_, _ = db.MarketflowUser.Delete().Where(marketflowuser.TenantID(tid)).Exec(ctx)
	})
}

// sentMail records the notices.
type sentMail struct{ subjects []string }

func (m *sentMail) Send(_ context.Context, _ string, msg notifications.Message) error {
	m.subjects = append(m.subjects, msg.Subject)
	return nil
}

// pairs is a test policy: only the listed pairs share.
func pairs(list ...string) func(context.Context, uuid.UUID) Policy {
	return func(context.Context, uuid.UUID) Policy {
		p := defaults()
		p.Mode, p.Pairs = ModePairs, list
		return p.normalise()
	}
}

// Owner, 2027-01-01: two distributors ask each other, a business of no known kind is told to say
// what it is, whoever it asks for.
func TestSimilarKindsAsk(t *testing.T) {
	db := openDB(t)
	ctx := context.Background()
	kind := func(name, k string) *ent.Tenant {
		return newBusiness(t, db, name).Update().SetBusinessType(k).SaveX(ctx)
	}
	one, two, other, soft := kind("One", "flp"), kind("Two", "flp"), kind("Other", "generic"), kind("Soft", "saas")
	s := &Service{DB: db, Logger: zap.NewNop(), PolicyFor: func(context.Context, uuid.UUID) Policy { return defaults().normalise() }}
	if sh, err := s.Request(ctx, one.ID, two.Slug, ""); err != nil || sh.Status != StatusPending {
		t.Fatalf("one of its own kind: %v %v", sh, err)
	}
	if _, err := s.Request(ctx, one.ID, soft.Slug, ""); !errors.Is(err, ErrNotAvailable) {
		t.Fatalf("another kind: %v", err)
	}
	for _, name := range []string{one.Slug, "no-such-" + uuid.NewString()} {
		if _, err := s.Request(ctx, other.ID, name, ""); !errors.Is(err, ErrNoType) {
			t.Fatalf("no kind, %s: %v", name, err)
		}
	}
}

func TestRequestByUsernameApproveRevoke(t *testing.T) {
	db := openDB(t)
	ctx := context.Background()
	src, dst := newBusiness(t, db, "Codevertex"), newBusiness(t, db, "Demo")
	other := newBusiness(t, db, "Other")
	v, a := approvedVideo(t, db, src.ID)
	withAdmin(t, db, src.ID, "owner-"+src.ID.String()[:8]+"@example.com")
	withAdmin(t, db, dst.ID, "admin-"+dst.ID.String()[:8]+"@example.com")
	mail := &sentMail{}
	s := &Service{DB: db, Logger: zap.NewNop(), Notify: mail, PolicyFor: pairs(src.Slug + ">" + dst.Slug)}

	sh, err := s.Request(ctx, dst.ID, strings.ToUpper(src.Slug), "for the YouTube review")
	if err != nil {
		t.Fatal(err)
	}
	if sh.Status != StatusPending || sh.Direction != DirRequest || sh.VersionID != nil {
		t.Fatalf("request %+v", sh)
	}
	// The target cannot answer its own request; a third business cannot see it at all.
	if _, err := s.Approve(ctx, dst.ID, sh.ID, &v.ID); !errors.Is(err, ErrWrongSide) {
		t.Fatalf("target approving: %v", err)
	}
	if _, err := s.Approve(ctx, other.ID, sh.ID, &v.ID); !ent.IsNotFound(err) {
		t.Fatalf("stranger approving: %v", err)
	}
	if _, err := s.Get(ctx, other.ID, sh.ID); !ent.IsNotFound(err) {
		t.Fatalf("stranger reading: %v", err)
	}
	// A request by username needs the source to pick the video.
	if _, err := s.Approve(ctx, src.ID, sh.ID, nil); !errors.Is(err, ErrInvalid) {
		t.Fatalf("no video: %v", err)
	}
	// Another business's version cannot be shared by the source.
	ov, _ := approvedVideo(t, db, other.ID)
	if _, err := s.Approve(ctx, src.ID, sh.ID, &ov.ID); !errors.Is(err, ErrInvalid) {
		t.Fatalf("someone else's video: %v", err)
	}
	// The source's file was counting down after its own post; sharing keeps it.
	db.CreativeAsset.UpdateOneID(a.ID).SetExpiresAt(time.Now().Add(time.Hour)).ExecX(ctx)
	sh, err = s.Approve(ctx, src.ID, sh.ID, &v.ID)
	if err != nil {
		t.Fatal(err)
	}
	if sh.Status != StatusActive || sh.AssetID == nil || *sh.AssetID != a.ID || sh.ExpiresAt == nil {
		t.Fatalf("approved %+v", sh)
	}
	if got := db.CreativeAsset.GetX(ctx, a.ID); got.ExpiresAt != nil {
		t.Fatal("a shared file must not keep its removal countdown")
	}
	if !Shared(ctx, db, v.ID) {
		t.Fatal("the version must count as shared")
	}
	if _, err := LiveForAsset(ctx, db, dst.ID, a.ID); err != nil {
		t.Fatalf("target's live share: %v", err)
	}
	if _, err := LiveForAsset(ctx, db, other.ID, a.ID); !ent.IsNotFound(err) {
		t.Fatalf("a stranger has no share: %v", err)
	}

	// The target sees the video, marked by its owner; the source sees it on its given list.
	got, err := s.List(ctx, dst.ID, SideTarget, "live")
	if err != nil || len(got) != 1 || got[0].Video == nil || got[0].Source != "Codevertex" || got[0].Video.Words == "" {
		t.Fatalf("received %+v %v", got, err)
	}
	given, err := s.List(ctx, src.ID, SideSource, "live")
	if err != nil || len(given) != 1 || given[0].Target != "Demo" || given[0].RequestedBy != "" {
		t.Fatalf("given %+v %v", given, err)
	}

	// A post waiting to go out is cancelled when the share is revoked; a published one stays.
	waiting := db.PublishJob.Create().SetTenantID(dst.ID).SetAssetID(a.ID).SetConnectedAccountID(uuid.New()).
		SetPlatform("youtube").SetScheduledAt(time.Now().Add(time.Hour)).SetDedupeKey(uuid.NewString()).SaveX(ctx)
	published := db.PublishJob.Create().SetTenantID(dst.ID).SetAssetID(a.ID).SetConnectedAccountID(uuid.New()).
		SetPlatform("youtube").SetScheduledAt(time.Now()).SetStatus("published").SetDedupeKey(uuid.NewString()).SaveX(ctx)
	if _, err := s.Revoke(ctx, src.ID, sh.ID); err != nil {
		t.Fatal(err)
	}
	if j := db.PublishJob.GetX(ctx, waiting.ID); j.Status != "cancelled" {
		t.Fatalf("waiting post %s", j.Status)
	}
	if j := db.PublishJob.GetX(ctx, published.ID); j.Status != "published" {
		t.Fatalf("published post %s", j.Status)
	}
	if Shared(ctx, db, v.ID) {
		t.Fatal("a revoked share keeps nothing")
	}
	if _, err := LiveByID(ctx, db, dst.ID, sh.ID); !ent.IsNotFound(err) {
		t.Fatalf("revoked share is not live: %v", err)
	}
	// Both businesses have it in their activity log.
	for _, tid := range []uuid.UUID{src.ID, dst.ID} {
		n := db.AuditLog.Query().Where(auditlog.TenantID(tid), auditlog.EventIn(EvApproved, EvRevoked)).CountX(ctx)
		if n != 2 {
			t.Fatalf("tenant %s audit rows %d", tid, n)
		}
	}
	// The source's admins got the request, the requester the decision, both the end.
	want := []string{"Demo asks to post one of your videos", "Codevertex shared a video with you"}
	if len(mail.subjects) < 4 || mail.subjects[0] != want[0] || mail.subjects[1] != want[1] {
		t.Fatalf("notices %q", mail.subjects)
	}
}

// An unknown username, the caller's own business and a pair the platform does not allow answer
// the same refusal, and each counts toward the daily limit.
func TestNoEnumerationAndRateLimit(t *testing.T) {
	db := openDB(t)
	ctx := context.Background()
	src, dst := newBusiness(t, db, "Codevertex"), newBusiness(t, db, "Demo")
	stranger := newBusiness(t, db, "Stranger")
	s := &Service{DB: db, Logger: zap.NewNop(), PolicyFor: func(context.Context, uuid.UUID) Policy {
		p := defaults()
		p.Mode, p.Pairs = ModePairs, []string{src.Slug + ">" + dst.Slug}
		p.RequestsPerDay = 4
		return p.normalise()
	}}
	for _, name := range []string{"no-such-business-" + uuid.NewString(), dst.Slug, stranger.Slug, "VS-2222-2222"} {
		_, err := s.Request(ctx, dst.ID, name, "")
		if !errors.Is(err, ErrNotAvailable) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	// Four tries today: the fifth is limited before any lookup, even for an allowed business.
	if _, err := s.Request(ctx, dst.ID, src.Slug, ""); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("fifth request: %v", err)
	}
	if n := db.CreativeShare.Query().Where(creativeshare.TargetTenantID(dst.ID)).CountX(ctx); n != 0 {
		t.Fatalf("refusals wrote %d share rows", n)
	}
}

func TestPendingCapDuplicateAndSharingOff(t *testing.T) {
	db := openDB(t)
	ctx := context.Background()
	src, dst := newBusiness(t, db, "Codevertex"), newBusiness(t, db, "Demo")
	off := false
	s := &Service{DB: db, Logger: zap.NewNop(), PolicyFor: func(_ context.Context, tid uuid.UUID) Policy {
		p := defaults()
		p.Pairs = []string{"*>" + dst.Slug}
		p.MaxPending = 1
		if off && tid == src.ID {
			p.Enabled = false
		}
		return p.normalise()
	}}
	if _, err := s.Request(ctx, dst.ID, src.Slug, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Request(ctx, dst.ID, src.Slug, ""); !errors.Is(err, ErrTooPending) {
		t.Fatalf("second while one waits: %v", err)
	}
	// Turning sharing off at the source makes it look like any refusal.
	off = true
	src2 := newBusiness(t, db, "Second")
	s.PolicyFor = func(_ context.Context, tid uuid.UUID) Policy {
		p := defaults()
		p.Pairs = []string{"*>*"}
		if tid == src2.ID {
			p.Enabled = false
		}
		return p.normalise()
	}
	if _, err := s.Request(ctx, dst.ID, src2.Slug, ""); !errors.Is(err, ErrNotAvailable) {
		t.Fatalf("sharing off at the source: %v", err)
	}
}

func TestOfferAcceptAndCodeRequests(t *testing.T) {
	db := openDB(t)
	ctx := context.Background()
	src, a1, a2 := newBusiness(t, db, "Codevertex"), newBusiness(t, db, "Demo"), newBusiness(t, db, "Partner")
	v, _ := approvedVideo(t, db, src.ID)
	s := &Service{DB: db, Logger: zap.NewNop(), PolicyFor: pairs(src.Slug + ">*")}

	// Offer: the target accepts, the source cannot accept for it.
	off, err := s.Offer(ctx, src.ID, v.ID, a1.Slug, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Approve(ctx, src.ID, off.ID, nil); !errors.Is(err, ErrWrongSide) {
		t.Fatalf("source accepting its own offer: %v", err)
	}
	// The target sees what it is offered before it accepts.
	got, _ := s.List(ctx, a1.ID, SideTarget, "live")
	if len(got) != 1 || got[0].Video == nil || !got[0].CanDecide {
		t.Fatalf("offer view %+v", got)
	}
	if _, err := s.Approve(ctx, a1.ID, off.ID, nil); err != nil {
		t.Fatal(err)
	}
	// The same video cannot be offered twice to the same business while shared.
	if _, err := s.Offer(ctx, src.ID, v.ID, a1.Slug, ""); !errors.Is(err, ErrConflict) {
		t.Fatalf("offer again: %v", err)
	}

	// A share code: a second business asks with it, the source approves; more than one business
	// can share one video.
	code, err := s.MakeCode(ctx, src.ID, v.ID)
	if err != nil || code.Code == nil {
		t.Fatalf("code %v %v", code, err)
	}
	req, err := s.Request(ctx, a2.ID, strings.ToLower(strings.ReplaceAll(*code.Code, "-", " ")), "")
	if err != nil {
		t.Fatal(err)
	}
	if req.Direction != DirCode || req.VersionID == nil || *req.VersionID != v.ID {
		t.Fatalf("code request %+v", req)
	}
	if _, err := s.Approve(ctx, src.ID, req.ID, nil); err != nil {
		t.Fatal(err)
	}
	if n := db.CreativeShare.Query().Where(creativeshare.VersionID(v.ID), creativeshare.StatusEQ(StatusActive)).CountX(ctx); n != 2 {
		t.Fatalf("active shares %d", n)
	}
	// A closed code answers like an unknown one.
	if _, err := s.Revoke(ctx, src.ID, code.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Request(ctx, newBusiness(t, db, "Late").ID, *code.Code, ""); !errors.Is(err, ErrNotAvailable) {
		t.Fatalf("closed code: %v", err)
	}

	// Deleting the ad ends every share with it.
	if n := s.EndForVersions(ctx, src.ID, []uuid.UUID{v.ID}, "the business deleted the ad"); n != 2 {
		t.Fatalf("ended %d", n)
	}
	if Shared(ctx, db, v.ID) {
		t.Fatal("ended shares keep nothing")
	}
}

func TestSweepEndsExpiredShares(t *testing.T) {
	db := openDB(t)
	ctx := context.Background()
	src, dst := newBusiness(t, db, "Codevertex"), newBusiness(t, db, "Demo")
	v, _ := approvedVideo(t, db, src.ID)
	s := &Service{DB: db, Logger: zap.NewNop(), PolicyFor: pairs(src.Slug + ">" + dst.Slug)}
	sh, err := s.Offer(ctx, src.ID, v.ID, dst.Slug, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Approve(ctx, dst.ID, sh.ID, nil); err != nil {
		t.Fatal(err)
	}
	// Its time is up: it no longer counts as live, and the sweep ends it.
	db.CreativeShare.UpdateOneID(sh.ID).SetExpiresAt(time.Now().Add(-time.Minute)).ExecX(ctx)
	if Shared(ctx, db, v.ID) {
		t.Fatal("an expired share keeps nothing")
	}
	if _, err := s.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	if got := db.CreativeShare.GetX(ctx, sh.ID); got.Status != StatusEnded || got.EndReason == "" {
		t.Fatalf("swept %+v", got)
	}
}

// A tenant row can switch sharing off or tighten limits for that business, never widen the pairs.
func TestLoadPolicyTenantRowCannotWidenPairs(t *testing.T) {
	db := openDB(t)
	ctx := context.Background()
	tn := newBusiness(t, db, "Tight")
	db.ServiceConfig.Create().SetTenantID(tn.ID).SetConfigKey(PolicyKey).
		SetConfigValue(`{"enabled":false,"mode":"open","pairs":["*>*"],"max_pending":2}`).SaveX(ctx)
	platform := LoadPolicy(ctx, db, uuid.Nil)
	p := LoadPolicy(ctx, db, tn.ID)
	if p.Enabled || p.MaxPending != 2 || p.Mode != platform.Mode || len(p.Pairs) != len(platform.Pairs) {
		t.Fatalf("tenant policy %+v, platform %+v", p, platform)
	}
}
