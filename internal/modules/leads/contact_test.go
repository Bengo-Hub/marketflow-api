package leads

import (
	"context"
	"errors"
	"testing"

	"github.com/bengobox/marketflow-api/internal/ent/lead"
)

func TestValidPhone(t *testing.T) {
	good := []string{"0712345678", "0712 345 678", "0110-123-456", "+254712345678", "+254 712 345 678", "254712345678",
		"+44 20 7946 0958", "+1 (415) 555-0100", "712345678"}
	bad := []string{"", "071234567", "07123456789", "12ab", "+12345678", "+1234567890123456", "0712345678 ext 2", "++254712345678"}
	for _, p := range good {
		if !ValidPhone(p) {
			t.Errorf("ValidPhone(%q) = false", p)
		}
	}
	for _, p := range bad {
		if ValidPhone(p) {
			t.Errorf("ValidPhone(%q) = true", p)
		}
	}
}

func TestCheckContact(t *testing.T) {
	s := func(v string) *string { return &v }
	cases := []struct {
		email, phone *string
		code         string
	}{
		{nil, nil, "missing_contact"},
		{s(" "), s("0712345678"), "missing_email"},
		{s("a@b.co"), nil, "missing_phone"},
		{s("a@localhost"), s("0712345678"), "invalid_email"},
		{s("Ann <a@b.co>"), s("0712345678"), "invalid_email"},
		{s("a@b.co"), s("07123"), "invalid_phone"},
		{s(" a@b.co "), s("+254 712 345 678"), ""},
	}
	for _, c := range cases {
		err := CheckContact(c.email, c.phone)
		if (err == nil) != (c.code == "") || (err != nil && err.Code != c.code) {
			t.Errorf("CheckContact(%v, %v) = %v, want %q", c.email, c.phone, err, c.code)
		}
	}
}

// A sign-up path refuses a lead without both; a machine path saves it flagged, and the flag goes
// once a later submission brings the missing phone.
func TestCaptureContactRule(t *testing.T) {
	svc, client := newLeadsTestService(t)
	ctx := context.Background()
	tid := seedLeadsTenant(t, client)
	cleanActivities(t, client, tid)
	t.Cleanup(func() { _, _ = client.Lead.Delete().Where(lead.TenantID(tid)).Exec(context.Background()) })

	_, err := svc.Capture(ctx, CreateInput{TenantID: tid, Source: "booking", LeadType: "customer", Email: strp("ann@example.com"), RequireContact: true})
	var cerr *ContactError
	if !errors.As(err, &cerr) || cerr.Code != "missing_phone" {
		t.Fatalf("sign-up without phone: %v", err)
	}
	if n, _ := client.Lead.Query().Where(lead.TenantID(tid)).Count(ctx); n != 0 {
		t.Fatalf("a refused sign-up made %d leads", n)
	}

	res, err := svc.Capture(ctx, CreateInput{TenantID: tid, Source: "meta_ad", LeadType: "customer", Email: strp("ann@example.com")})
	if err != nil || !res.Created {
		t.Fatalf("machine path: %+v %v", res, err)
	}
	miss, _ := res.Lead.Metadata[MetaMissingContact].([]any)
	if len(miss) != 1 || miss[0] != "phone" {
		t.Fatalf("missing_contact = %v", res.Lead.Metadata[MetaMissingContact])
	}
	again, err := svc.Capture(ctx, CreateInput{TenantID: tid, Source: "booking", LeadType: "customer",
		Email: strp("ann@example.com"), Phone: strp("0712 345 678"), RequireContact: true})
	if err != nil || again.Created {
		t.Fatalf("resubmission: %+v %v", again, err)
	}
	if _, ok := again.Lead.Metadata[MetaMissingContact]; ok || again.Lead.Phone == nil {
		t.Fatalf("flag kept after the phone arrived: %v", again.Lead.Metadata)
	}
}
