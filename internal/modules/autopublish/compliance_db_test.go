package autopublish

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/modules/creative"
	"github.com/bengobox/marketflow-api/internal/modules/publishing"
	"github.com/bengobox/marketflow-api/internal/platform/compliance"
)

// words answers every review with one verdict.
type words struct {
	verdict compliance.Verdict
	err     error
}

func (f *words) Review(context.Context, uuid.UUID, []compliance.Line, string, string) (compliance.Verdict, error) {
	return f.verdict, f.err
}

func (f *words) MediaWords(context.Context, uuid.UUID, string, bool) (compliance.Words, error) {
	return compliance.Words{}, f.err
}

func (f *fixture) gate(r compliance.Reviewer) {
	f.p.Studio = creative.NewService(f.db, zap.NewNop()).WithCompliance(&compliance.Gate{AI: r, Logger: zap.NewNop(),
		MayOverride: func(context.Context, uuid.UUID) bool { return true }})
}

// Nobody watches the end of a veto window: any finding, even a soft one, cancels the waiting posts
// and hands the video to the owner with the reason.
func TestWordsWithADoubtGoToTheOwner(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.gate(&words{verdict: compliance.Verdict{Status: compliance.StatusQuality, Full: true,
		Findings: []compliance.Finding{{Quote: "best", Reason: "Nothing backs it."}}}})
	v, jobs := f.video(t, StateScheduled, f.now.Add(-time.Minute), publishing.StatusPending)
	if err := f.p.Advance(ctx, f.tid, v.ID); err != nil {
		t.Fatal(err)
	}
	got := f.db.CreativeVersion.GetX(ctx, v.ID)
	st := readState(got)
	if got.Status != creative.StatusReady || st.State != StateHeld || !strings.Contains(st.Reason, `"best": Nothing backs it`) {
		t.Fatalf("%s %v", got.Status, st.Raw)
	}
	if j := f.db.PublishJob.GetX(ctx, jobs[0].ID); j.Status != publishing.StatusCancelled {
		t.Fatalf("the post is %s", j.Status)
	}
}

// While nobody can read the words the post moves on instead of going out unread; after a day the
// owner gets it. Words that are read in time go out.
func TestWordsNobodyCouldRead(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	r := &words{err: errors.New("down")}
	f.gate(r)
	v, jobs := f.video(t, StateScheduled, f.now.Add(-time.Minute), publishing.StatusPending)
	other, _ := f.video(t, StateScheduled, f.now.Add(-time.Minute), publishing.StatusPending)
	for _, id := range []uuid.UUID{v.ID, other.ID} {
		if err := f.p.Advance(ctx, f.tid, id); err != nil {
			t.Fatal(err)
		}
	}
	st := readState(f.db.CreativeVersion.GetX(ctx, v.ID))
	if st.State != StateScheduled || st.Raw[wordsCheckFailedKey] == nil {
		t.Fatalf("the first failure is kept and the post waits: %v", st.Raw)
	}
	if j := f.db.PublishJob.GetX(ctx, jobs[0].ID); j.Status != publishing.StatusPending || !j.ScheduledAt.After(f.now) {
		t.Fatalf("the due post moves on: %s %v", j.Status, j.ScheduledAt)
	}

	r.err, r.verdict = nil, compliance.Verdict{Status: compliance.StatusPass, Full: true}
	if err := f.p.Advance(ctx, f.tid, other.ID); err != nil {
		t.Fatal(err)
	}
	if st := readState(f.db.CreativeVersion.GetX(ctx, other.ID)); st.State != StateReleased {
		t.Fatalf("read in time: %v", st.Raw)
	}

	r.err = errors.New("down")
	f.p.now = func() time.Time { return f.now.Add(25 * time.Hour) }
	if err := f.p.Advance(ctx, f.tid, v.ID); err != nil {
		t.Fatal(err)
	}
	if st := readState(f.db.CreativeVersion.GetX(ctx, v.ID)); st.State != StateHeld || !strings.Contains(st.Reason, "could not be checked for 24 hours") {
		t.Fatalf("handed over: %v", st.Raw)
	}
}
