package leads

import (
	"testing"

	"github.com/google/uuid"
)

// The webhook and the form poll build the same lead: same fixed id, same ids in metadata, and
// only the path that found it differs.
func TestMetaFormLeadSameForBothPaths(t *testing.T) {
	tid := uuid.New()
	hook := MetaFormLead(tid, "L1", "f1", "pg1", "a1", "c1", "meta_leadgen")
	poll := MetaFormLead(tid, "L1", "f1", "pg1", "a1", "c1", "meta_form_poll")
	if hook.ID == nil || poll.ID == nil || *hook.ID != *poll.ID || *hook.ID != MetaLeadID(tid, "L1") {
		t.Fatal("both paths must share the fixed lead id")
	}
	if poll.Source != "meta_ad" || poll.Metadata["meta_form_id"] != "f1" || poll.Metadata["webhook_source"] != "meta_form_poll" {
		t.Fatalf("poll lead %+v", poll)
	}
	if MetaFormLead(tid, "", "f1", "pg1", "", "", "meta_leadgen").ID != nil {
		t.Fatal("no leadgen id, no fixed id")
	}
}
