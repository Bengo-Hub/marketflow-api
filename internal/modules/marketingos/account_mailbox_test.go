package marketingos

import "testing"

func TestAccountFactsMailbox(t *testing.T) {
	a := AccountFacts{Email: "info@shop.co.ke", Mailboxes: map[string]string{"sales": "sales@shop.co.ke", "legal": " "}}
	if got := a.Mailbox("sales"); got != "sales@shop.co.ke" {
		t.Fatalf("sales = %q", got)
	}
	if got := a.Mailbox("legal"); got != "info@shop.co.ke" {
		t.Fatalf("blank legal should fall back to the contact email, got %q", got)
	}
	if got := (AccountFacts{Email: "info@shop.co.ke"}).Mailbox("billing"); got != "info@shop.co.ke" {
		t.Fatalf("no mailboxes should fall back, got %q", got)
	}
}
