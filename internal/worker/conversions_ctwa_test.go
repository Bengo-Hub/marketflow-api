package worker

import (
	"testing"

	"github.com/bengobox/marketflow-api/internal/ent"
)

func TestMetaCAPIRowCTWA(t *testing.T) {
	const page = "https://m.example/f/gel"
	web := metaCAPIRow(&ConversionEvent{EventName: "Purchase", Value: 1500, Currency: "KES", UserAgent: "Phone"}, 1, map[string]any{"em": []string{"h"}}, "", page)
	if web["action_source"] != "website" || web["event_source_url"] != page || web["user_data"].(map[string]any)["client_user_agent"] != "Phone" ||
		web["custom_data"].(map[string]any)["value"] != 1500.0 {
		t.Fatalf("website: %v", web)
	}
	// Without the page or the browser Meta does not take it as a website event.
	for _, ev := range []*ConversionEvent{{EventName: "Lead", UserAgent: "Phone"}, {EventName: "Lead"}} {
		row := metaCAPIRow(ev, 1, map[string]any{}, "", map[bool]string{true: "", false: page}[ev.UserAgent != ""])
		if row["action_source"] != "system_generated" || row["event_source_url"] != nil || row["custom_data"] != nil {
			t.Errorf("incomplete website event: %v", row)
		}
	}
	// A lead of a form inside Facebook is matched by Meta's own number, as the CRM's event.
	form := metaCAPIRow(&ConversionEvent{EventName: "Lead", LeadgenID: "1234567890123456"}, 1, map[string]any{}, "", "")
	custom := form["custom_data"].(map[string]any)
	if form["action_source"] != "system_generated" || form["user_data"].(map[string]any)["lead_id"] != int64(1234567890123456) ||
		custom["event_source"] != "crm" || custom["lead_event_source"] != "MarketFlow" || custom["value"] != nil {
		t.Errorf("form lead: %v", form)
	}
	ctwa := metaCAPIRow(&ConversionEvent{EventName: "Purchase", CtwaClid: "ARAk"}, 1, map[string]any{"em": []string{"h"}}, "waba9", page)
	ud := ctwa["user_data"].(map[string]any)
	if ctwa["action_source"] != "business_messaging" || ctwa["messaging_channel"] != "whatsapp" || ud["ctwa_clid"] != "ARAk" || ud["whatsapp_business_account_id"] != "waba9" {
		t.Fatalf("ctwa: %v", ctwa)
	}
	if _, leaked := ud["em"]; leaked {
		t.Fatal("a messaging event carries the click id, not the hashed email")
	}
}

func TestCTWALeadIsAdAttributed(t *testing.T) {
	if !adAttributed(&ent.Lead{Source: "ctwa"}) {
		t.Fatal("a ctwa lead's sale must reach CAPI")
	}
}
