package creative

import (
	"errors"
	"strings"
	"testing"
)

// A refused upload says what was wrong with the file, not a guess between two reasons.
func TestVideoRefusedNamesTheReason(t *testing.T) {
	got := videoRefused(errors.New("this file type is not accepted (video/webm)"))
	for _, want := range []string{"video/webm", "MP4 or MOV"} {
		if !strings.Contains(got, want) {
			t.Fatalf("%q misses %q", got, want)
		}
	}
}
