package creative

import (
	"testing"

	"github.com/google/uuid"
)

// A redraw's old poster is left out of the live-drafts count, so an owner at the limit can redraw.
func TestReplacedVersion(t *testing.T) {
	id := uuid.New()
	if got := replacedVersion(map[string]any{"redraw_of": id.String()}); len(got) != 1 || got[0] != id {
		t.Fatalf("redraw_of = %v", got)
	}
	if got := replacedVersion(nil); got != nil {
		t.Fatalf("no carry = %v", got)
	}
	if got := replacedVersion(map[string]any{"redraw_of": "nope"}); got != nil {
		t.Fatalf("bad id = %v", got)
	}
}
