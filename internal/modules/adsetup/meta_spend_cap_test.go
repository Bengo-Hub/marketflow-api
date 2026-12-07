package adsetup

import (
	"context"
	"strings"
	"testing"
)

// An account with no spending limit gets one set through the API, in the account's currency; a
// limit at or under what was spent is refused before any call.
func TestMetaSpendCapIsSetThroughTheAPI(t *testing.T) {
	reads := metaReads()
	reads["/v27.0/act_77?"+actFields] = `{"account_status":1,"currency":"USD","spend_cap":"0","amount_spent":"2509","funding_source":"9"}`
	f := &fake{reads: reads, write: `{"success":true}`}
	in := metaIn(f.server(t))
	items := metaChecklist(context.Background(), in)
	it := find(t, items, "meta.spend_cap")
	if it.Status != StatusInfo || it.Fix == nil || it.Fix.Label != "Set the limit" {
		t.Fatalf("item %+v", it)
	}
	run := func(v string) error {
		return runFix(context.Background(), items, fixRequest{Item: "meta.spend_cap", Token: it.Fix.Token, Input: map[string]string{"limit": v}})
	}
	for _, bad := range []string{"", "abc", "-5", "25"} {
		if err := run(bad); err == nil {
			t.Errorf("limit %q was accepted", bad)
		}
	}
	if len(f.writes) != 0 {
		t.Fatalf("a refused limit reached Meta: %v", f.writes)
	}
	if err := run("50"); err != nil {
		t.Fatal(err)
	}
	if len(f.writes) != 1 || !strings.HasPrefix(f.writes[0], "/v27.0/act_77 ") || !strings.Contains(f.writes[0], "spend_cap=50") || strings.Contains(f.writes[0], "spend_cap=5000") {
		t.Fatalf("write %v", f.writes)
	}
	// Without the permission the fix is not offered.
	in.Scopes = []string{"ads_read"}
	if find(t, metaChecklist(context.Background(), in), "meta.spend_cap").Fix != nil {
		t.Error("offered without ads_management")
	}
}
