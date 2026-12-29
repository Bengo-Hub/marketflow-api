package worker

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	eventslib "github.com/Bengo-Hub/shared-events"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/connectedaccount"
	"github.com/bengobox/marketflow-api/internal/ent/contact"
	"github.com/bengobox/marketflow-api/internal/ent/creativeasset"
	"github.com/bengobox/marketflow-api/internal/ent/creativeshare"
	"github.com/bengobox/marketflow-api/internal/ent/person"
	"github.com/bengobox/marketflow-api/internal/ent/publishjob"
	"github.com/bengobox/marketflow-api/internal/ent/tenant"
	"github.com/bengobox/marketflow-api/internal/ent/testimonial"
	"github.com/bengobox/marketflow-api/internal/modules/brandimages"
)

// memFiles is a file store that notes what was deleted; refuse names the keys it cannot delete.
type memFiles struct {
	deleted []string
	refuse  string
}

func (m *memFiles) Enabled() bool { return true }
func (m *memFiles) Delete(_ context.Context, ref string) error {
	if m.refuse != "" && strings.Contains(ref, m.refuse) {
		return errors.New("storage said no")
	}
	m.deleted = append(m.deleted, ref)
	return nil
}

func purgeMsg(t *testing.T, tid uuid.UUID, change func(*eventslib.Event)) fakeMsg {
	t.Helper()
	evt := eventslib.NewTenantPurgeEvent(tid, "gone", eventslib.PurgeReasonTenantDeleted)
	if change != nil {
		change(evt)
	}
	raw, err := evt.ToJSON()
	if err != nil {
		t.Fatal(err)
	}
	return fakeMsg{data: raw}
}

// seedPurge gives a business one row in the tables that were forgotten before, a file of its own, a
// brand picture, a testimonial upload, and a video whose file belongs to another business.
func seedPurge(t *testing.T, db *ent.Client, tid, other uuid.UUID) {
	t.Helper()
	ctx := context.Background()
	id := tid.String()
	db.Tenant.UpdateOneID(tid).SetMetadata(map[string]any{brandimages.MetadataKey: []map[string]any{
		{"id": "own", "key": brandimages.Prefix(tid) + "own.jpg"},
		{"id": "shared", "key": "https://media.example.com/marketflow/pool/shared.jpg", "shared": "pool"}}}).ExecX(ctx)
	acc := db.ConnectedAccount.Create().SetTenantID(tid).SetPlatform("meta").SetAccountType("facebook_page").
		SetExternalID("x-" + id).SetDisplayName("Page").SetTokenCiphertext("sealed").SaveX(ctx)
	b := db.CreativeBrief.Create().SetTenantID(tid).SetTitle("t").SaveX(ctx)
	v := db.CreativeVersion.Create().SetTenantID(tid).SetBriefID(b.ID).SetVersionNo(1).SetKind("video").SetFormat("1080x1920").SetStatus("approved").SaveX(ctx)
	a := db.CreativeAsset.Create().SetTenantID(tid).SetVersionID(v.ID).SetKind("video").
		SetStorageKey("marketflow/" + id + "/creative-drafts/v.mp4").SetURL("https://media.example.com/v.mp4").SaveX(ctx)
	db.CreativeAsset.Create().SetTenantID(tid).SetVersionID(v.ID).SetKind("poster").
		SetStorageKey("marketflow/" + other.String() + "/creative-drafts/lent.jpg").SetURL("https://media.example.com/lent.jpg").SaveX(ctx)
	db.PublishJob.Create().SetTenantID(tid).SetAssetID(a.ID).SetConnectedAccountID(acc.ID).SetPlatform("facebook").
		SetScheduledAt(time.Now()).SetDedupeKey(uuid.NewString()).SaveX(ctx)
	db.CreativeShare.Create().SetSourceTenantID(tid).SetTargetTenantID(other).SetVersionID(v.ID).SetAssetID(a.ID).
		SetDirection("offer").SetStatus("active").SetExpiresAt(time.Now().Add(time.Hour)).SaveX(ctx)
	db.Testimonial.Create().SetTenantID(tid).SetAuthorName("Jane").SetBody("Good").
		SetMetadata(map[string]any{"media_key": "marketflow/" + id + "/testimonials/t.mp4"}).SaveX(ctx)
}

func TestTenantPurge(t *testing.T) {
	db := openWorkerTestDB(t)
	raw, err := sql.Open("pgx", testWorkerPostgresDSN)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	ctx := context.Background()
	gone, stays := seedTenant(t, db, "purge-gone"), seedTenant(t, db, "purge-stays")
	seedPurge(t, db, gone, stays)
	role := db.MarketflowRole.Create().SetTenantID(gone).SetRoleCode("marketflow_admin").SetName("Admin").SaveX(ctx)
	if _, err := raw.ExecContext(ctx, `INSERT INTO role_permissions (role_id, permission_id) SELECT $1, id FROM marketflow_permissions LIMIT 1`, role.ID); err != nil {
		t.Fatal(err)
	}
	// One person only the deleted business knows, and one the other business knows too.
	phone := func(n string) string { return "+2547" + n + gone.String()[:4] }
	only, both := db.Person.Create().SetPhone(phone("01")).SetPhoneE164(phone("01")).SaveX(ctx), db.Person.Create().SetPhone(phone("02")).SetPhoneE164(phone("02")).SaveX(ctx)
	for _, c := range []struct{ tid, person uuid.UUID }{{gone, only.ID}, {gone, both.ID}, {stays, both.ID}} {
		db.Contact.Create().SetTenantID(c.tid).SetFirstName("Jane").SetPersonID(c.person).SaveX(ctx)
	}
	t.Cleanup(func() {
		_, _ = db.CreativeShare.Delete().Where(creativeshare.SourceTenantID(gone)).Exec(ctx)
		_, _ = db.Contact.Delete().Where(contact.TenantIDIn(gone, stays)).Exec(ctx)
		_, _ = db.Person.Delete().Where(person.IDIn(only.ID, both.ID)).Exec(ctx)
	})

	files := &memFiles{}
	h := NewTenantPurgeHandler(raw, files, nil, zap.NewNop())

	// Anything but a confirmed purge deletes nothing.
	for name, change := range map[string]func(*eventslib.Event){
		"not confirmed":  func(e *eventslib.Event) { e.Payload["confirmed"] = false },
		"unknown reason": func(e *eventslib.Event) { e.Payload["reason"] = "tidy up" },
	} {
		if err := h.Handle(ctx, purgeMsg(t, gone, change)); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	if len(files.deleted) != 0 || !db.Tenant.Query().Where(tenant.ID(gone)).ExistX(ctx) {
		t.Fatalf("an unconfirmed purge deleted something: %v", files.deleted)
	}

	// Twice: the event may come again.
	for range 2 {
		if err := h.Handle(ctx, purgeMsg(t, gone, nil)); err != nil {
			t.Fatal(err)
		}
	}
	left := map[string]int{
		"tenant":            db.Tenant.Query().Where(tenant.ID(gone)).CountX(ctx),
		"connected account": db.ConnectedAccount.Query().Where(connectedaccount.TenantID(gone)).CountX(ctx),
		"publish job":       db.PublishJob.Query().Where(publishjob.TenantID(gone)).CountX(ctx),
		"asset":             db.CreativeAsset.Query().Where(creativeasset.TenantID(gone)).CountX(ctx),
		"share":             db.CreativeShare.Query().Where(creativeshare.SourceTenantID(gone)).CountX(ctx),
		"testimonial":       db.Testimonial.Query().Where(testimonial.TenantID(gone)).CountX(ctx),
		"contact":           db.Contact.Query().Where(contact.TenantID(gone)).CountX(ctx),
		"person":            db.Person.Query().Where(person.ID(only.ID)).CountX(ctx),
	}
	for what, n := range left {
		if n != 0 {
			t.Errorf("%d %s left of the deleted business", n, what)
		}
	}
	if !db.Tenant.Query().Where(tenant.ID(stays)).ExistX(ctx) || !db.Contact.Query().Where(contact.TenantID(stays), contact.PersonID(both.ID)).ExistX(ctx) {
		t.Error("the other business lost its contact or the person they share")
	}
	slices.Sort(files.deleted)
	want := []string{"marketflow/" + gone.String() + "/creative-drafts/v.mp4", brandimages.Prefix(gone) + "own.jpg", "marketflow/" + gone.String() + "/testimonials/t.mp4"}
	slices.Sort(want)
	if !slices.Equal(files.deleted, want) {
		t.Errorf("files deleted %v, want %v", files.deleted, want)
	}
}

// Storage that refuses a file does not keep the business's rows: the team is told instead.
func TestTenantPurgeTellsAboutFilesLeft(t *testing.T) {
	db := openWorkerTestDB(t)
	raw, err := sql.Open("pgx", testWorkerPostgresDSN)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	gone, other := seedTenant(t, db, "purge-files"), uuid.New()
	seedPurge(t, db, gone, other)
	t.Cleanup(func() {
		_, _ = db.CreativeShare.Delete().Where(creativeshare.SourceTenantID(gone)).Exec(context.Background())
	})
	var kinds []string
	alert := func(_ context.Context, _, text, kind, key string) {
		if !strings.Contains(text, gone.String()) || key != gone.String() {
			t.Errorf("alert about %q: %s", key, text)
		}
		kinds = append(kinds, kind)
	}
	h := NewTenantPurgeHandler(raw, &memFiles{refuse: "v.mp4"}, alert, zap.NewNop())
	if err := h.Handle(context.Background(), purgeMsg(t, gone, nil)); err != nil {
		t.Fatal(err)
	}
	if db.Tenant.Query().Where(tenant.ID(gone)).ExistX(context.Background()) {
		t.Error("the business is still there")
	}
	h.OnFinalFailure(context.Background(), purgeMsg(t, gone, nil))
	if !slices.Equal(kinds, []string{"tenant-purge-files", "tenant-purge-failed"}) {
		t.Errorf("alerts %v", kinds)
	}
}

func TestTenantPurgeWaitsOnTheTenantStream(t *testing.T) {
	r := &Registry{cfg: &Config{}}
	if got := r.streamFor(NewTenantPurgeHandler(nil, nil, nil, zap.NewNop()).Subject()); got != eventslib.TenantStream {
		t.Errorf("purge on stream %q", got)
	}
	if got := r.streamFor(NewUnsubscribeHandler(nil, zap.NewNop()).Subject()); got != "notifications" {
		t.Errorf("opt-out on stream %q", got)
	}
	// Without a database the event must stay for the next try.
	if err := NewTenantPurgeHandler(nil, nil, nil, zap.NewNop()).Handle(context.Background(), purgeMsg(t, uuid.New(), nil)); err == nil {
		t.Error("a purge without a database was taken as done")
	}
}

func TestUnsubscribeHandler(t *testing.T) {
	db := openWorkerTestDB(t)
	ctx := context.Background()
	tid := seedTenant(t, db, "optout")
	t.Cleanup(func() { _, _ = db.Contact.Delete().Where(contact.TenantID(tid)).Exec(ctx) })
	email, phone := "jane-"+tid.String()[:6]+"@example.com", "+254712345678"
	c := db.Contact.Create().SetTenantID(tid).SetFirstName("Jane").SetEmail(email).SetEmailNormalized(email).
		SetPhone(phone).SetPhoneSubscriberDigits(lastNine(phone)).SetSubscribedEmail(true).SetSubscribedSms(true).SaveX(ctx)

	at := time.Date(2026, 12, 20, 9, 30, 0, 0, time.UTC)
	msg := func(payload map[string]any) fakeMsg {
		evt := eventslib.NewEvent("recipient.unsubscribed", "notification", uuid.New(), tid, payload)
		evt.Timestamp = at
		raw, err := evt.ToJSON()
		if err != nil {
			t.Fatal(err)
		}
		return fakeMsg{data: raw}
	}
	h := NewUnsubscribeHandler(db, zap.NewNop())
	for _, p := range []map[string]any{
		{"tenant_id": "", "channel": "email", "address": email},          // a platform opt-out
		{"tenant_id": tid.String(), "channel": "email", "address": " "},  // nobody named
		{"tenant_id": tid.String(), "channel": "sms", "address": "0712"}, // no whole number
	} {
		if err := h.Handle(ctx, msg(p)); err != nil {
			t.Fatalf("%v: %v", p, err)
		}
	}
	if got := db.Contact.GetX(ctx, c.ID); !got.SubscribedEmail || !got.SubscribedSms {
		t.Fatal("an event about nobody changed the contact")
	}
	if err := h.Handle(ctx, msg(map[string]any{"tenant_id": tid.String(), "channel": "whatsapp", "address": "0712 345 678"})); err != nil {
		t.Fatal(err)
	}
	got := db.Contact.GetX(ctx, c.ID)
	if got.SubscribedSms || !got.SubscribedEmail {
		t.Errorf("a STOP on WhatsApp: sms %v email %v", got.SubscribedSms, got.SubscribedEmail)
	}
	if out, _ := got.Metadata["opted_out"].(map[string]any); out["phone"] != at.Format(time.RFC3339) {
		t.Errorf("opt-out time %v, want the time of the event", got.Metadata["opted_out"])
	}
}
