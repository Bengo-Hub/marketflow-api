package tenantmerge

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"testing"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	eventslib "github.com/Bengo-Hub/shared-events"
	"github.com/google/uuid"
	_ "github.com/jackc/pgx/v5/stdlib"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/activity"
	"github.com/bengobox/marketflow-api/internal/ent/contact"
	"github.com/bengobox/marketflow-api/internal/ent/lead"
	"github.com/bengobox/marketflow-api/internal/ent/outboxevent"
	"github.com/bengobox/marketflow-api/internal/ent/serviceconfig"
	"github.com/bengobox/marketflow-api/internal/ent/task"
	enttenant "github.com/bengobox/marketflow-api/internal/ent/tenant"
	"github.com/bengobox/marketflow-api/internal/ent/testimonial"
)

const testDSN = "postgres://postgres:postgres@localhost:5432/marketflow?sslmode=disable"

type nook struct {
	client *ent.Client
	svc    *Service
	req    eventslib.TenantMergeRequest
}

// openNook seeds The Nook's marketflow shape (24 December 2026): three guests, two of them already
// Urban Loft customers (one by email, one by phone), and its own WhatsApp number and contact email.
func openNook(t *testing.T, history bool) nook {
	t.Helper()
	if os.Getenv("SKIP_POSTGRES_TESTS") != "" {
		t.Skip("SKIP_POSTGRES_TESTS set")
	}
	db, err := sql.Open("pgx", testDSN)
	if err != nil {
		t.Skipf("local postgres unavailable: %v", err)
	}
	if err := db.Ping(); err != nil {
		_ = db.Close()
		t.Skipf("local postgres unreachable (expected at %s): %v", testDSN, err)
	}
	c := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.Postgres, db)))
	ctx := context.Background()
	src, tgt, outlet := uuid.New(), uuid.New(), uuid.New()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(c.Tenant.Create().SetID(src).SetName("The Nook").SetSlug("nook-" + src.String()).SetWhatsappNumber("+254700000156").
		SetMetadata(map[string]any{"contact_email": "hello@thenook.test"}).Exec(ctx))
	must(c.Tenant.Create().SetID(tgt).SetName("Urban Loft").SetSlug("loft-" + tgt.String()).SetWhatsappNumber("+254700000623").
		SetMetadata(map[string]any{"tagline": "kept"}).Exec(ctx))
	t.Cleanup(func() {
		bg := context.Background()
		_, _ = c.OutboxEvent.Delete().Where(outboxevent.TenantIDIn(src, tgt)).Exec(bg)
		_, _ = c.ServiceConfig.Delete().Where(serviceconfig.TenantIDIn(src, tgt)).Exec(bg)
		_, _ = c.Testimonial.Delete().Where(testimonial.TenantIDIn(src, tgt)).Exec(bg)
		_, _ = c.Task.Delete().Where(task.TenantIDIn(src, tgt)).Exec(bg)
		_, _ = c.Activity.Delete().Where(activity.TenantIDIn(src, tgt)).Exec(bg)
		_, _ = c.Lead.Delete().Where(lead.TenantIDIn(src, tgt)).Exec(bg)
		_, _ = c.Contact.Delete().Where(contact.TenantIDIn(src, tgt)).Exec(bg)
		_, _ = c.Tenant.Delete().Where(enttenant.IDIn(src, tgt)).Exec(bg)
		_ = c.Close()
	})
	customer := func(tenant uuid.UUID, email, digits string) {
		t.Helper()
		q := c.Contact.Create().SetTenantID(tenant).SetContactType("customer").SetLifecycleStage("customer")
		if email != "" {
			q.SetEmail(email).SetEmailNormalized(email)
		}
		if digits != "" {
			q.SetPhone("+254" + digits).SetPhoneSubscriberDigits(digits)
		}
		must(q.Exec(ctx))
	}
	customer(tgt, "ama@guest.test", "")
	customer(tgt, "", "712000002")
	customer(src, "ama@guest.test", "712000001")
	customer(src, "", "712000002")
	customer(src, "", "712000003")

	req := eventslib.TenantMergeRequest{
		MergeID: uuid.New(), SourceID: src, SourceSlug: "the-nook", TargetID: tgt, TargetSlug: "urban-loft", HQOutletID: outlet,
		Steps: []eventslib.TenantMergeStep{{Service: "notifications"}, {Service: StepName, History: history}},
	}
	return nook{client: c, svc: New(c, nil, zap.NewNop()), req: req}
}

func (n nook) answers(t *testing.T, outcome string) []map[string]any {
	t.Helper()
	rows, err := n.client.OutboxEvent.Query().Where(outboxevent.TenantID(n.req.TargetID),
		outboxevent.AggregateType(StepName+".tenant.merge"), outboxevent.EventType(outcome)).All(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var out []map[string]any
	for _, r := range rows {
		var ev struct {
			Payload map[string]any `json:"payload"`
		}
		if err := json.Unmarshal(r.Payload, &ev); err != nil {
			t.Fatal(err)
		}
		out = append(out, ev.Payload)
	}
	return out
}

func TestHandleMovesTheNook(t *testing.T) {
	n := openNook(t, false)
	ctx := context.Background()
	res, err := n.svc.Handle(ctx, n.req)
	if err != nil {
		t.Fatal(err)
	}
	if res.Rows != 3 || res.Folded != 2 || res.Moved["contacts"] != 3 {
		t.Fatalf("result %+v", res)
	}
	if left, _ := n.client.Contact.Query().Where(contact.TenantID(n.req.SourceID)).Count(ctx); left != 0 {
		t.Fatalf("%d guests left on The Nook", left)
	}
	if total, _ := n.client.Contact.Query().Where(contact.TenantID(n.req.TargetID)).Count(ctx); total != 3 {
		t.Fatalf("Urban Loft has %d contacts, want its 2 plus 1 new guest", total)
	}
	tgt, _ := n.client.Tenant.Get(ctx, n.req.TargetID)
	profiles, _ := tgt.Metadata[MetaOutletProfiles].(map[string]any)
	p, _ := profiles[n.req.HQOutletID.String()].(map[string]any)
	if p["whatsapp_number"] != "+254700000156" || p["contact_email"] != "hello@thenook.test" || p["name"] != "The Nook" {
		t.Fatalf("outlet profile %v", tgt.Metadata)
	}
	if tgt.Metadata["tagline"] != "kept" || *tgt.WhatsappNumber != "+254700000623" {
		t.Fatalf("Urban Loft's own profile changed: %v %v", tgt.Metadata, *tgt.WhatsappNumber)
	}
	if a := n.answers(t, eventslib.TenantMergeCompleted); len(a) != 1 || a[0]["rows"] != float64(3) || a[0]["service"] != StepName {
		t.Fatalf("answers %v", a)
	}

	again, err := n.svc.Handle(ctx, n.req)
	if err != nil || !again.Already || again.Rows != 3 {
		t.Fatalf("redelivery %+v %v", again, err)
	}
	if a := n.answers(t, eventslib.TenantMergeCompleted); len(a) != 2 {
		t.Fatalf("a redelivery answers again: %d answers", len(a))
	}
}

func TestHandleWithHistory(t *testing.T) {
	n := openNook(t, true)
	ctx := context.Background()
	c := n.client
	src, tgt := n.req.SourceID, n.req.TargetID
	if err := c.Lead.Create().SetTenantID(src).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if err := c.Activity.Create().SetTenantID(src).SetEntityType("contact").SetEntityID(uuid.New()).SetActivityType("note").Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if err := c.Task.Create().SetTenantID(src).SetEntityType("contact").SetEntityID(uuid.New()).SetTitle("Call back").Exec(ctx); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"same", "nook-only"} {
		if err := c.Testimonial.Create().SetTenantID(src).SetAuthorName("Guest").SetBody("Lovely stay").SetFingerprint(f).Exec(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.Testimonial.Create().SetTenantID(tgt).SetAuthorName("Guest").SetBody("Lovely stay").SetFingerprint("same").Exec(ctx); err != nil {
		t.Fatal(err)
	}

	res, err := n.svc.Handle(ctx, n.req)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]int{"contacts": 3, "leads": 1, "activities": 1, "tasks": 1, "testimonials": 1}
	for table, w := range want {
		if res.Moved[table] != w {
			t.Errorf("%s moved %d, want %d (%+v)", table, res.Moved[table], w, res)
		}
	}
	if res.Rows != 7 || res.Left["testimonials"] != 1 {
		t.Fatalf("result %+v", res)
	}
	l, _ := c.Lead.Query().Where(lead.TenantID(tgt)).Only(ctx)
	if l == nil || l.TenantID != tgt || l.Metadata["outlet_id"] != n.req.HQOutletID.String() || l.Metadata["merged_from"] != "the-nook" {
		t.Fatalf("lead %+v", l)
	}
}

func TestHandleBlocksDeals(t *testing.T) {
	n := openNook(t, false)
	ctx := context.Background()
	c := n.client
	pl, err := c.Pipeline.Create().SetTenantID(n.req.SourceID).SetName("Bookings").Save(ctx)
	if err != nil {
		t.Fatal(err)
	}
	st, err := c.PipelineStage.Create().SetTenantID(n.req.SourceID).SetPipelineID(pl.ID).SetName("New").Save(ctx)
	if err != nil {
		t.Fatal(err)
	}
	d, err := c.Deal.Create().SetTenantID(n.req.SourceID).SetTitle("Weekend").SetPipelineID(pl.ID).SetStageID(st.ID).Save(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		bg := context.Background()
		_ = c.Deal.DeleteOneID(d.ID).Exec(bg)
		_ = c.PipelineStage.DeleteOneID(st.ID).Exec(bg)
		_ = c.Pipeline.DeleteOneID(pl.ID).Exec(bg)
	})
	if _, err := n.svc.Handle(ctx, n.req); !errors.Is(err, ErrCannotMerge) {
		t.Fatalf("deals: %v, want ErrCannotMerge", err)
	}
	if left, _ := c.Contact.Query().Where(contact.TenantID(n.req.SourceID)).Count(ctx); left != 3 {
		t.Fatalf("moved guests although the step refused: %d left", left)
	}
}

func TestHandleIgnoresOtherStepsAndNeedsOutlet(t *testing.T) {
	n := openNook(t, false)
	ctx := context.Background()
	other := n.req
	other.Steps = []eventslib.TenantMergeStep{{Service: "treasury"}}
	if res, err := n.svc.Handle(ctx, other); err != nil || !res.Skipped {
		t.Fatalf("not our step: %+v %v", res, err)
	}
	noOutlet := n.req
	noOutlet.HQOutletID = uuid.Nil
	if _, err := n.svc.Handle(ctx, noOutlet); !errors.Is(err, ErrCannotMerge) {
		t.Fatalf("no outlet: %v", err)
	}
	if err := n.svc.Fail(ctx, noOutlet, "no outlet"); err != nil {
		t.Fatal(err)
	}
	if a := n.answers(t, eventslib.TenantMergeFailed); len(a) != 1 || a[0]["reason"] != "no outlet" {
		t.Fatalf("failed answers %v", a)
	}
}

func TestHandleSyncsTargetFirst(t *testing.T) {
	n := openNook(t, false)
	var asked uuid.UUID
	n.svc.ensureTenant = func(_ context.Context, id uuid.UUID, _ string) error {
		asked = id
		return errors.New("auth down")
	}
	if _, err := n.svc.Handle(context.Background(), n.req); err == nil || errors.Is(err, ErrCannotMerge) {
		t.Fatalf("sync failure: %v, want a retryable error", err)
	}
	if asked != n.req.TargetID {
		t.Fatalf("synced %s, want the target", asked)
	}
}
