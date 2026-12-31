package worker

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/chatsession"
	"github.com/bengobox/marketflow-api/internal/modules/leads"
)

// mailWords is a mail's text as a reader sees it, one line each, links as "text <url>".
func mailWords(m chatMail) string {
	out := []string{m.Title, m.Intro}
	for _, c := range m.Chats {
		out = append(out, c.Label, c.Name, c.Status, c.Started, c.Phone, c.WhatsApp, c.Email)
		out = append(append(out, c.ToDo...), c.Note)
		for _, msg := range c.Messages {
			who := "Vera"
			if msg.Visitor {
				who = "Visitor"
			}
			for _, l := range msg.Lines {
				line := who + ": "
				if l.Bullet {
					line += "* "
				}
				for _, p := range l.Parts {
					if line += p.Text; p.URL != "" {
						line += " <" + p.URL + ">"
					}
				}
				out = append(out, line)
			}
		}
	}
	return strings.Join(append(out, m.Footer), "\n")
}

// A chat answer reaches the business readable: lists as lists, links under their own words, no
// markup signs. On 2026-12-31 a list of couriers arrived as one run of text.
func TestMailLines(t *testing.T) {
	got := mailLines("Yes, we deliver to **Kisumu**.\n\n- Easy Coach, about KES 300\n* G4S\n[**Order** online](https://shop.example/x?a=1&b=2), or see https://www.shop.example/list/.")
	want := []chatMailLine{
		{Parts: []chatMailPart{{Text: "Yes, we deliver to Kisumu."}}},
		{Bullet: true, Parts: []chatMailPart{{Text: "Easy Coach, about KES 300"}}},
		{Bullet: true, Parts: []chatMailPart{{Text: "G4S"}}},
		{Parts: []chatMailPart{{Text: "Order online", URL: "https://shop.example/x?a=1&b=2"}, {Text: ", or see "},
			{Text: "shop.example/list", URL: "https://www.shop.example/list/"}, {Text: "."}}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v", got)
	}
	if len(mailLines(" \n ")) != 0 {
		t.Fatal("an empty message writes nothing")
	}
	if l := mailLines("https://example.com/" + strings.Repeat("a", 80)); len([]rune(l[0].Parts[0].Text)) > 48 {
		t.Fatalf("a long address runs out of the mail: %q", l[0].Parts[0].Text)
	}
}

// chatMailExample is two chats as a business gets them: one lead who waits for a total, and one
// visitor who left nothing.
func chatMailExample() (string, chatMail) {
	leadID := uuid.MustParse("00000000-0000-0000-0000-000000000001")
	at := func(s string) time.Time { v, _ := time.Parse(time.RFC3339, s); return v }
	a := &ent.ChatSession{ID: uuid.MustParse("00000000-0000-0000-0000-00000000000a"), LeadID: &leadID, Escalations: 1,
		StartedAt: at("2026-12-31T12:05:00Z"),
		Metadata:  map[string]any{metaHandoffAt: "2026-12-31T12:07:00Z", metaHandoffQuestion: "Send the total with delivery to Kisumu"},
		Messages: []map[string]any{
			{"role": "user", "content": "Do you deliver to Kisumu?", "timestamp": "2026-12-31T12:05:00Z"},
			{"role": "assistant", "timestamp": "2026-12-31T12:05:00Z", "content": "Yes, we deliver to **Kisumu**. You can choose:\n\n- Easy Coach, about KES 300\n- Guardian, about KES 350\n- G4S, about KES 490\n\n[Order online](https://shop.example/toothgel?ref=1) and I send you the total."},
			{"role": "user", "content": "Sawa, tuma total", "timestamp": "2027-01-01T05:10:00Z"},
			{"role": "assistant", "content": "Karibu! Nitakutumia total leo.", "timestamp": "2027-01-01T05:10:00Z"},
		}}
	b := &ent.ChatSession{ID: uuid.MustParse("00000000-0000-0000-0000-00000000000b"), StartedAt: at("2026-12-31T13:00:00Z"), Metadata: map[string]any{},
		Messages: []map[string]any{
			{"role": "user", "content": "What are your opening hours?", "timestamp": "2026-12-31T13:00:00Z"},
			{"role": "assistant", "content": "Monday to Saturday, 8:00 to 18:00.", "timestamp": "2026-12-31T13:00:00Z"},
		}}
	who := map[uuid.UUID]chatVisitor{a.ID: {Name: "Jane Example", Phone: "+254700000001", WhatsApp: "https://wa.me/254700000001", Email: "jane@example.com"}}
	return chatSummaryMail(leads.PlatformLeadFilter(), who, []chatPart{{s: a}, {s: b}})
}

// The mail's data is exactly testdata/chat_mail.json. notifications-api keeps the same file
// (cmd/worker/testdata/chat_mail.json) and draws it in its own test, so neither side can rename a
// field alone. UPDATE_CHAT_MAIL=1 writes the file again: copy it over then.
func TestChatMailMatchesWhatTheTemplateDraws(t *testing.T) {
	_, m := chatMailExample()
	got, err := json.MarshalIndent(m.data("Example Shop"), "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join("testdata", "chat_mail.json")
	if os.Getenv("UPDATE_CHAT_MAIL") != "" {
		if err := os.MkdirAll("testdata", 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, append(got, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var a, b any
	_ = json.Unmarshal(got, &a)
	_ = json.Unmarshal(raw, &b)
	if !reflect.DeepEqual(a, b) {
		t.Fatalf("the mail's data changed:\n%s", got)
	}
	if first := m.Chats[0].Messages; first[0].Time != "15:05" || first[2].Time != "1 January, 08:10" || first[3].Time != "08:10" {
		t.Errorf("times = %q %q %q", first[0].Time, first[2].Time, first[3].Time)
	}
}

// Names and numbers come from the business's own records only, and a chat held to check the
// assistant is in no mail at all.
func TestChatVisitorsAndTestChats(t *testing.T) {
	db := openWorkerTestDB(t)
	ctx := context.Background()
	tid, other := seedTenant(t, db, "chatmail"), seedTenant(t, db, "chatmail-other")
	mine := db.Lead.Create().SetTenantID(tid).SetSource("widget").SetFirstName("Jane").SetPhone("0700000001").SaveX(ctx)
	theirs := db.Lead.Create().SetTenantID(other).SetSource("widget").SetFirstName("Secret").SaveX(ctx)
	a := &ent.ChatSession{ID: uuid.New(), LeadID: &mine.ID}
	b := &ent.ChatSession{ID: uuid.New(), LeadID: &theirs.ID}
	who, err := chatVisitors(ctx, db, db.Tenant.GetX(ctx, tid), []*ent.ChatSession{a, b, {ID: uuid.New()}})
	if err != nil {
		t.Fatal(err)
	}
	if v := who[a.ID]; v.Name != "Jane" || v.WhatsApp != "https://wa.me/254700000001" {
		t.Errorf("visitor = %+v", v)
	}
	if v := who[b.ID]; v != (chatVisitor{}) {
		t.Errorf("another business's lead was read: %+v", v)
	}

	t.Cleanup(func() { _, _ = db.ChatSession.Delete().Where(chatsession.TenantID(tid)).Exec(ctx) })
	plain := db.ChatSession.Create().SetTenantID(tid).SaveX(ctx)
	empty := db.ChatSession.Create().SetTenantID(tid).SetMetadata(map[string]any{"page": "/"}).SaveX(ctx)
	db.ChatSession.Create().SetTenantID(tid).SetMetadata(map[string]any{metaChatTest: true}).SaveX(ctx)
	ids := db.ChatSession.Query().Where(chatsession.TenantID(tid), notTestChat).Order(ent.Asc(chatsession.FieldStartedAt)).IDsX(ctx)
	if !reflect.DeepEqual(ids, []uuid.UUID{plain.ID, empty.ID}) {
		t.Errorf("sessions for mails = %v", ids)
	}
}

// A new lead's alert names what Vera's form promised them, first, and what they wrote.
func TestLeadAlertNamesThePromise(t *testing.T) {
	first := "Mary"
	l := &ent.Lead{FirstName: &first, Source: "vera_widget_next_step",
		QualificationAnswers: map[string]any{"step": "ingredients", "wants": "aloe  gel"}}
	it := alertItem(l, &ent.Tenant{BusinessType: "flp"}, "https://p/x")
	_, body := leadAlertText([]leadAlertItem{it}, 15*time.Minute)
	for _, want := range []string{"Vera promised them, please do it first: Send the full ingredient list, sugars included", "They wrote: aloe gel", "Came in from: the chat on your site"} {
		if !strings.Contains(body, want) {
			t.Errorf("alert lacks %q:\n%s", want, body)
		}
	}
	l.QualificationAnswers = map[string]any{"step": "unknown"}
	if it := alertItem(l, &ent.Tenant{BusinessType: "flp"}, ""); it.ToDo != "" {
		t.Errorf("an unknown step promised %q", it.ToDo)
	}
}
