package contacts

import (
	"context"
	"testing"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/contact"
	"github.com/bengobox/marketflow-api/internal/ent/lead"
)

// TestReachFiltersAndLeadFormConsent: a broadcast can narrow the audience to contact types, to
// contacts from leads and to lead statuses, and a lead-form contact counts as consenting unless
// it opted out of that channel (owner, 13 December 2026).
func TestReachFiltersAndLeadFormConsent(t *testing.T) {
	svc, client := newContactsTestService(t)
	ctx := context.Background()
	tid := uuid.New()
	seedTenant(t, client, tid)
	t.Cleanup(func() {
		bg := context.Background()
		_, _ = client.Contact.Delete().Where(contact.TenantID(tid)).Exec(bg)
		_, _ = client.Lead.Delete().Where(lead.TenantID(tid)).Exec(bg)
	})
	mkLead := func(status string) uuid.UUID {
		l, err := client.Lead.Create().SetTenantID(tid).SetSource("meta_ad").SetStatus(status).Save(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return l.ID
	}
	mk := func(ctype string, leadID *uuid.UUID, meta map[string]any, subscribed bool) *ent.Contact {
		b := client.Contact.Create().SetTenantID(tid).SetContactType(ctype).SetLifecycleStage("lead").
			SetEmail("c" + suffix4() + "@example.com").SetSubscribedEmail(subscribed).SetMetadata(meta)
		if leadID != nil {
			b.SetLeadID(*leadID)
		}
		c, err := b.Save(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	qualified, lost := mkLead("qualified"), mkLead("lost")
	customer := mk("customer", nil, map[string]any{}, true)
	fresh := mk("prospect", &qualified, map[string]any{}, false)
	optedOut := mk("prospect", &lost, map[string]any{OptedOutKey: map[string]any{"email": "2026-12-01T00:00:00Z"}}, false)
	plain := mk("prospect", nil, map[string]any{}, false)

	ids := func(q map[string][]string) map[uuid.UUID]bool {
		rows, err := svc.Reach(ctx, tid, reachFilters(tid, q), nil, 100)
		if err != nil {
			t.Fatal(err)
		}
		out := map[uuid.UUID]bool{}
		for _, r := range rows {
			out[r.ID] = true
		}
		return out
	}
	if got := ids(map[string][]string{"contact_types": {"prospect"}}); len(got) != 3 || got[customer.ID] {
		t.Fatalf("prospects: %v", got)
	}
	if got := ids(map[string][]string{"from_leads": {"true"}}); len(got) != 2 || !got[fresh.ID] || !got[optedOut.ID] {
		t.Fatalf("from leads: %v", got)
	}
	if got := ids(map[string][]string{"lead_statuses": {"qualified,new"}}); len(got) != 1 || !got[fresh.ID] {
		t.Fatalf("qualified leads: %v", got)
	}
	if got := ids(nil); len(got) != 4 {
		t.Fatalf("no filter: %v", got)
	}

	if _, err := client.Contact.UpdateOneID(plain.ID).SetBirthMonth(12).SetBirthDay(14).Save(ctx); err != nil {
		t.Fatal(err)
	}
	if got := ids(map[string][]string{"birth_month": {"12"}, "birth_day": {"14"}}); len(got) != 1 || !got[plain.ID] {
		t.Fatalf("born on 14 December: %v", got)
	}
	if got := ids(map[string][]string{"birth_month": {"13"}, "birth_day": {"14"}}); len(got) != 0 {
		t.Fatalf("a malformed birthday filter must match no one: %v", got)
	}

	if e, _ := MarketingOf(fresh, false); !e.Offers || !consentRecorded(fresh) {
		t.Fatal("a lead-form contact counts as consenting")
	}
	if e, s := MarketingOf(optedOut, false); e.Offers || !s.Offers {
		t.Fatalf("an email opt-out must hold (email %v, sms %v)", e, s)
	}
	if e, _ := MarketingOf(plain, false); e.Offers || e.Greetings || consentRecorded(plain) {
		t.Fatal("a contact with no lead and no consent stays without consent")
	}
	if e, _ := MarketingOf(customer, false); !e.Offers {
		t.Fatal("a subscribed customer keeps consent")
	}
}
