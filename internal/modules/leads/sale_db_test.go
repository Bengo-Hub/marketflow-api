package leads

import (
	"context"
	"testing"
	"time"

	entsql "entgo.io/ent/dialect/sql"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	entcontact "github.com/bengobox/marketflow-api/internal/ent/contact"
	"github.com/bengobox/marketflow-api/internal/ent/deal"
	"github.com/bengobox/marketflow-api/internal/ent/lead"
	"github.com/bengobox/marketflow-api/internal/ent/nurtureenrollment"
	"github.com/bengobox/marketflow-api/internal/ent/nurturesequence"
	"github.com/bengobox/marketflow-api/internal/ent/outboxevent"
	"github.com/bengobox/marketflow-api/internal/ent/pipeline"
	"github.com/bengobox/marketflow-api/internal/ent/pipelinestage"
	"github.com/bengobox/marketflow-api/internal/modules/deals"
	"github.com/bengobox/marketflow-api/internal/platform/adconversions"
)

func saleOf(ref string, amount float64) Sale {
	return Sale{Ref: ref, Source: SalePOS, Amount: amount, Currency: "KES", At: time.Now(), Reported: true}
}

// A lead who buys is converted once, with the sale on it, linked to the contact, and with no new
// open deal; its follow-ups end.
func TestConvertOnSale(t *testing.T) {
	svc, db := newLeadsTestService(t)
	ctx := context.Background()
	tid := seedDealsTenant(t, db)
	t.Cleanup(func() {
		_, _ = db.NurtureEnrollment.Delete().Where(nurtureenrollment.TenantID(tid)).Exec(ctx)
		_, _ = db.NurtureSequence.Delete().Where(nurturesequence.TenantID(tid)).Exec(ctx)
	})
	l := db.Lead.Create().SetTenantID(tid).SetFirstName("Amina").SetPhone("0712 345 678").SetStatus("contacted").SaveX(ctx)
	c := db.Contact.Create().SetTenantID(tid).SetPhone("+254712345678").SetPhoneSubscriberDigits("712345678").SaveX(ctx)
	seq := db.NurtureSequence.Create().SetTenantID(tid).SetName("Follow-up").SetTriggerEvent("lead.created").SetSteps([]map[string]any{}).SaveX(ctx)
	e := db.NurtureEnrollment.Create().SetTenantID(tid).SetSequenceID(seq.ID).SetLeadID(l.ID).SetStatus("active").SetNextStepAt(time.Now()).SaveX(ctx)

	// Nobody the business knows, and a free item, change nothing.
	for _, x := range []struct {
		b Buyer
		s Sale
	}{{Buyer{Phone: "0799000111"}, saleOf("pos:0", 900)}, {Buyer{ContactID: c.ID}, saleOf("pos:free", 0)}, {Buyer{ContactID: uuid.New()}, saleOf("pos:x", 5)}} {
		if got, err := svc.ConvertOnSale(ctx, tid, x.b, x.s); err != nil || got != nil {
			t.Fatalf("%v %v: %v %v", x.b, x.s, got, err)
		}
	}
	got, err := svc.ConvertOnSale(ctx, tid, Buyer{ContactID: c.ID}, saleOf("pos:1", 1500))
	if err != nil || got == nil || got.ID != l.ID {
		t.Fatalf("not converted: %v %v", got, err)
	}
	after := db.Lead.GetX(ctx, l.ID)
	sale, _ := after.Metadata[MetaSale].(map[string]any)
	if after.Status != "converted" || after.ConvertedAt == nil || sale["ref"] != "pos:1" || sale["amount"] != 1500.0 || sale["currency"] != "KES" {
		t.Fatalf("lead %s %v %v", after.Status, after.ConvertedAt, after.Metadata)
	}
	if linked := db.Contact.GetX(ctx, c.ID).LeadID; linked == nil || *linked != l.ID {
		t.Fatalf("contact not linked: %v", linked)
	}
	if e = db.NurtureEnrollment.GetX(ctx, e.ID); e.Status != "cancelled" || e.ExitReason == nil || *e.ExitReason != ExitConverted {
		t.Fatalf("follow-up still runs: %s %v", e.Status, e.ExitReason)
	}
	mine := func(s *entsql.Selector) { s.Where(entsql.EQ(s.C(lead.FieldTenantID), tid)) }
	if _, err := svc.repairDeals(ctx, time.Now().Add(-time.Hour), mine); err != nil {
		t.Fatal(err)
	}
	if n := db.Deal.Query().Where(deal.TenantID(tid)).CountX(ctx); n != 0 {
		t.Fatalf("a customer got %d open deals", n)
	}

	// The next purchase, and the same one again, leave the lead as it is.
	for _, ref := range []string{"pos:1", "pos:2"} {
		if again, err := svc.ConvertOnSale(ctx, tid, Buyer{ContactID: c.ID}, saleOf(ref, 99)); err != nil || again != nil {
			t.Fatalf("%s converted again: %v %v", ref, again, err)
		}
	}
}

// Which lead a sale counts for.
func TestConvertOnSaleLeavesOtherLeads(t *testing.T) {
	svc, db := newLeadsTestService(t)
	ctx := context.Background()
	tid := seedDealsTenant(t, db)
	now := time.Now()
	add := func(phone, status, kind string, age time.Duration) *ent.Lead {
		return db.Lead.Create().SetTenantID(tid).SetPhone(phone).SetStatus(status).SetLeadType(kind).SetCreatedAt(now.Add(-age)).SaveX(ctx)
	}
	const day = 24 * time.Hour
	add("0700000001", "contacted", "customer", 100*day) // older than the window
	add("0700000002", "lost", "customer", day)
	add("0700000003", "contacted", "recruit", day)
	add("0700000004", "contacted", "customer", 40*day) // an older enquiry of somebody converted since
	add("0700000004", "converted", "customer", 10*day)
	newest := add("0700000005", "qualified", "customer", 5*day)
	add("0700000005", "contacted", "customer", 50*day)
	for _, phone := range []string{"0700000001", "0700000002", "0700000003", "0700000004"} {
		if l, err := svc.ConvertOnSale(ctx, tid, Buyer{Phone: phone}, saleOf("pos:"+phone, 100)); err != nil || l != nil {
			t.Errorf("%s converted %v %v", phone, l, err)
		}
	}
	if l, err := svc.ConvertOnSale(ctx, tid, Buyer{Phone: "+254 700 000 005"}, saleOf("pos:5", 100)); err != nil || l == nil || l.ID != newest.ID {
		t.Errorf("newest lead not converted: %v %v", l, err)
	}
	// A sale from before the enquiry is not its result.
	fresh := add("0700000006", "new", "customer", 0)
	old := saleOf("pos:6", 100)
	old.At = now.Add(-3 * day)
	if l, err := svc.ConvertOnSale(ctx, tid, Buyer{Phone: "0700000006"}, old); err != nil || l != nil {
		t.Errorf("a sale of three days ago converted today's lead: %v %v", l, err)
	}
	db.ServiceConfig.Create().SetTenantID(tid).SetConfigKey(KeyConvertOnSale).SetConfigValue("off").ExecX(ctx)
	if l, err := svc.ConvertOnSale(ctx, tid, Buyer{Phone: "0700000006"}, saleOf("pos:7", 100)); err != nil || l != nil {
		t.Errorf("converted while off: %v %v", l, err)
	}
	if s := db.Lead.GetX(ctx, fresh.ID).Status; s != "new" {
		t.Errorf("status %s", s)
	}
}

// A won deal converts its lead and tells the ad accounts its value once; a sale that covers a deal
// wins it, a smaller one does not.
func TestDealsAndSales(t *testing.T) {
	svc, db := newLeadsTestService(t)
	ctx := context.Background()
	tid := seedDealsTenant(t, db)
	p := db.Pipeline.Create().SetTenantID(tid).SetName("Sales").SaveX(ctx)
	st := db.PipelineStage.Create().SetTenantID(tid).SetPipelineID(p.ID).SetName("New").SetStageOrder(0).SaveX(ctx)
	t.Cleanup(func() {
		_, _ = db.PipelineStage.Delete().Where(pipelinestage.TenantID(tid)).Exec(ctx)
		_, _ = db.Pipeline.Delete().Where(pipeline.TenantID(tid)).Exec(ctx)
	})
	seed := func(phone string, value float64) (*ent.Lead, *ent.Deal) {
		l := db.Lead.Create().SetTenantID(tid).SetPhone(phone).SetStatus("contacted").SetSource("meta_ad").SaveX(ctx)
		d := db.Deal.Create().SetTenantID(tid).SetTitle(phone).SetPipelineID(p.ID).SetStageID(st.ID).SetLeadID(l.ID).SetValue(value).SetCurrency("KES").SaveX(ctx)
		return l, d
	}
	ds := deals.NewService(db, zap.NewNop()).WithOnWon(svc.DealWon)

	l, d := seed("0711000001", 5000)
	for range 2 {
		if _, err := ds.MarkWon(ctx, tid, d.ID); err != nil {
			t.Fatal(err)
		}
	}
	if got := db.Lead.GetX(ctx, l.ID); got.Status != "converted" {
		t.Fatalf("lead of a won deal is %s", got.Status)
	}
	if n := db.OutboxEvent.Query().Where(outboxevent.ID(adconversions.OutboxID(tid, "deal:"+d.ID.String()))).CountX(ctx); n != 1 {
		t.Fatalf("%d purchase reports", n)
	}
	_, big := seed("0711000002", 5000)
	_, small := seed("0711000003", 900)
	for _, phone := range []string{"0711000002", "0711000003"} {
		if l, err := svc.ConvertOnSale(ctx, tid, Buyer{Phone: phone}, saleOf("pos:"+phone, 1000)); err != nil || l == nil {
			t.Fatalf("%s: %v %v", phone, l, err)
		}
	}
	if s := db.Deal.GetX(ctx, big.ID).Status; s != "open" {
		t.Errorf("a 1000 sale closed a 5000 deal: %s", s)
	}
	if got := db.Deal.GetX(ctx, small.ID); got.Status != "won" || got.WonAt == nil {
		t.Errorf("a 1000 sale left a 900 deal %s", got.Status)
	}
	// A deal made by hand has only a contact.
	c := db.Contact.Create().SetTenantID(tid).SetPhone("0711000004").SetPhoneSubscriberDigits("711000004").SaveX(ctx)
	byHand := db.Lead.Create().SetTenantID(tid).SetPhone("0711000004").SetStatus("new").SaveX(ctx)
	hand := db.Deal.Create().SetTenantID(tid).SetTitle("By hand").SetPipelineID(p.ID).SetStageID(st.ID).SetContactID(c.ID).SaveX(ctx)
	if _, err := ds.MarkWon(ctx, tid, hand.ID); err != nil {
		t.Fatal(err)
	}
	if s := db.Lead.GetX(ctx, byHand.ID).Status; s != "converted" {
		t.Errorf("lead of the contact's won deal is %s", s)
	}
	if got := db.Contact.Query().Where(entcontact.ID(c.ID)).OnlyX(ctx); got.LeadID == nil || *got.LeadID != byHand.ID {
		t.Errorf("contact link %v", got.LeadID)
	}
}
