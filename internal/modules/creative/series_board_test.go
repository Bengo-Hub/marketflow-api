package creative

import (
	"testing"
	"time"

	"github.com/bengobox/marketflow-api/internal/ent"
)

func TestPartStatus(t *testing.T) {
	v := func(no int, status string) *ent.CreativeVersion { return &ent.CreativeVersion{VersionNo: no, Status: status} }
	at := time.Now()
	cases := []struct {
		name     string
		archived bool
		versions []*ent.CreativeVersion
		post     postState
		want     string
	}{
		{"nothing made yet", false, nil, postState{}, PartPlanned},
		{"only rejected versions", false, []*ent.CreativeVersion{v(1, "rejected"), v(2, "superseded")}, postState{}, PartPlanned},
		{"rendering", false, []*ent.CreativeVersion{v(1, "queued")}, postState{}, PartMaking},
		{"latest version wins", false, []*ent.CreativeVersion{v(1, "failed"), v(2, "ready")}, postState{}, PartToReview},
		{"failed", false, []*ent.CreativeVersion{v(1, "approved"), v(2, "failed")}, postState{}, PartFailed},
		{"approved", false, []*ent.CreativeVersion{v(1, "approved")}, postState{}, PartApproved},
		{"post planned", false, []*ent.CreativeVersion{v(1, "approved")}, postState{scheduled: true}, PartPosting},
		{"posted beats planned", false, []*ent.CreativeVersion{v(1, "approved")}, postState{posted: true, postedAt: &at, scheduled: true}, PartPosted},
		{"archived first", true, []*ent.CreativeVersion{v(1, "approved")}, postState{posted: true}, PartArchived},
	}
	for _, c := range cases {
		if got := partStatus(c.archived, c.versions, c.post); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}
