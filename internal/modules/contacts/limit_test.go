package contacts

import (
	"strings"
	"testing"
)

// Owner, 2026-12-02: the user's own import stops at max_contacts and says how many rows went in;
// a sync keeps every row, flagging those past the limit; no limit writes everything.
func TestImportGate(t *testing.T) {
	run := func(g *importGate, rows int) (write, flag, skip int) {
		for i := 0; i < rows; i++ {
			switch g.next() {
			case gateWrite:
				write++
			case gateFlag:
				flag++
			case gateSkip:
				skip++
			}
		}
		return
	}
	if w, f, s := run(&importGate{limit: 10, used: 7, stop: true}, 5); w != 3 || f != 0 || s != 2 {
		t.Fatalf("user import: %d %d %d", w, f, s)
	}
	if w, f, s := run(&importGate{limit: 10, used: 7}, 5); w != 3 || f != 2 || s != 0 {
		t.Fatalf("sync: %d %d %d", w, f, s)
	}
	if w, f, s := run(&importGate{limit: -1, stop: true}, 5); w != 5 || f != 0 || s != 0 {
		t.Fatalf("no limit: %d %d %d", w, f, s)
	}
	msg := LimitMessage(3, 10, 2)
	for _, want := range []string{"Imported 3", "allows 10", "2 rows were not imported", "Upgrade"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("message %q lacks %q", msg, want)
		}
	}
}
