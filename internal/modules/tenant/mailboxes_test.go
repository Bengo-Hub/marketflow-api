package tenant

import "testing"

func TestMetadataMailboxes(t *testing.T) {
	got := metadataMailboxes(map[string]any{"mailboxes": map[string]any{"sales": " sales@x.co ", "legal": "", "billing": 3}})
	if len(got) != 1 || got["sales"] != "sales@x.co" {
		t.Fatalf("got %v", got)
	}
	if metadataMailboxes(nil) != nil || metadataMailboxes(map[string]any{"mailboxes": "x"}) != nil {
		t.Fatal("missing or malformed mailboxes should read as nil")
	}
}
