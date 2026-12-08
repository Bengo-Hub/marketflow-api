package adsmanager

import "testing"

func TestFormNameIsUniquePerBoost(t *testing.T) {
	if got := formName("Digitika · Leads", "120251212583970336"); got != "Digitika · Leads form 970336" {
		t.Fatalf("got %q", got)
	}
	if formName("A", "120251212583970336") == formName("A", "120251212583999999") {
		t.Fatal("two boosts with one name must get two form names")
	}
	if got := formName("A", ""); got != "A form" {
		t.Fatalf("no campaign id yet: %q", got)
	}
}
