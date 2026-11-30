package publishing

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// fakeReframer hands back a 9:16 copy, or an error.
type fakeReframer struct {
	calls int
	err   error
}

func (f *fakeReframer) Vertical(context.Context, string, string) (Video, string, error) {
	f.calls++
	if f.err != nil {
		return Video{}, "", f.err
	}
	return Video{URL: "https://m/v-1080x1920.mp4", Bytes: 30, DurationMS: 20000, Width: 1080, Height: 1920}, "copy-1", nil
}

func landscapeJob() *Job {
	j := newJob()
	j.AssetID = "asset-1"
	j.Video.Width, j.Video.Height = 1920, 1080
	return j
}

// A landscape ad goes to YouTube as its 9:16 copy, and every saved state names the copy so a
// resumed upload keeps sending the same file.
func TestRunnerPostsTheVerticalCopy(t *testing.T) {
	ad := &fakeAdapter{platform: YouTube, chunk: 10, statuses: []Result{{Done: true, Published: true, ExternalID: "v1"}}}
	st := &memStore{}
	rf := &fakeReframer{}
	r := NewRunner(st, fixedAccounts{}, switches{YouTube: true}, ad).WithReframer(rf)
	j := landscapeJob()
	if err := r.Step(context.Background(), j); err != nil {
		t.Fatal(err)
	}
	if j.Status != StatusPublished || rf.calls != 1 || j.Video.Height != 1920 {
		t.Fatalf("status=%s calls=%d video=%+v err=%q", j.Status, rf.calls, j.Video, j.Error)
	}
	for i, s := range st.saves {
		if s.State.VideoAssetID != "copy-1" {
			t.Fatalf("save %d lost the copy: %+v", i, s.State)
		}
	}
}

// A failed encode backs off like any platform error; without a reframer the shape is refused.
func TestRunnerReframeFailureAndNoReframer(t *testing.T) {
	ad := &fakeAdapter{platform: YouTube, chunk: 10}
	j := landscapeJob()
	r := NewRunner(&memStore{}, fixedAccounts{}, switches{YouTube: true}, ad).WithReframer(&fakeReframer{err: errors.New("busy")})
	if err := r.Step(context.Background(), j); err != nil {
		t.Fatal(err)
	}
	if j.Status != StatusPending || j.Attempts != 1 || ad.starts != 0 || !strings.Contains(j.Error, "busy") {
		t.Fatalf("want a retry: %+v", j)
	}

	j = landscapeJob()
	if err := NewRunner(&memStore{}, fixedAccounts{}, switches{YouTube: true}, ad).Step(context.Background(), j); err != nil {
		t.Fatal(err)
	}
	if j.Status != StatusFailed || !strings.Contains(j.Error, "vertical") {
		t.Fatalf("want the vertical refusal: %+v", j)
	}
}

// While the copy is being made the post waits a short while without using a try.
func TestRunnerWaitsForThePendingCopy(t *testing.T) {
	ad := &fakeAdapter{platform: YouTube, chunk: 10}
	j := landscapeJob()
	r := NewRunner(&memStore{}, fixedAccounts{}, switches{YouTube: true}, ad).WithReframer(&fakeReframer{err: ErrReframePending})
	now := r.Now()
	if err := r.Step(context.Background(), j); err != nil {
		t.Fatal(err)
	}
	if j.Status != StatusPending || j.Attempts != 0 || ad.starts != 0 || j.ScheduledAt.Before(now.Add(ReframePoll-time.Second)) {
		t.Fatalf("want a short wait without a try: %+v", j)
	}
}

// Each wait for the copy is longer up to the cap, and the post gives up after ReframeMaxWait.
func TestRunnerBacksOffThenGivesUpOnThePendingCopy(t *testing.T) {
	if d := reframeWait(1); d < ReframePoll || d > ReframePoll*6/5 {
		t.Fatalf("first wait %v", d)
	}
	if d := reframeWait(2); d < 2*ReframePoll || d > 2*ReframePoll*6/5 {
		t.Fatalf("second wait %v", d)
	}
	if d := reframeWait(50); d < reframeWaitCap || d > reframeWaitCap*6/5 {
		t.Fatalf("capped wait %v", d)
	}
	ad := &fakeAdapter{platform: YouTube, chunk: 10}
	j := landscapeJob()
	r := NewRunner(&memStore{}, fixedAccounts{}, switches{YouTube: true}, ad).WithReframer(&fakeReframer{err: ErrReframePending})
	if err := r.Step(context.Background(), j); err != nil {
		t.Fatal(err)
	}
	if j.State.ReframeWaits != 1 || j.State.ReframeSince == nil {
		t.Fatalf("wait not recorded: %+v", j.State)
	}
	old := r.Now().Add(-ReframeMaxWait - time.Minute)
	j.State.ReframeSince = &old
	if err := r.Step(context.Background(), j); err != nil {
		t.Fatal(err)
	}
	if j.Status != StatusFailed || !strings.Contains(j.Error, "45 minutes") || ad.starts != 0 {
		t.Fatalf("want a give-up after the longest wait: %+v", j)
	}
}

// The checks before scheduling judge the copy a vertical platform will get.
func TestAsPosted(t *testing.T) {
	land := Video{Width: 1920, Height: 1080}
	if v := AsPosted(YouTube, land, true); v.Width != 1080 || v.Height != 1920 {
		t.Fatalf("youtube copy = %+v", v)
	}
	if v := AsPosted(YouTube, land, false); v.Width != 1920 {
		t.Fatalf("no reframer must keep the source: %+v", v)
	}
	if p := Preflight(YouTube, AsPosted(YouTube, land, true), Post{}, []string{"https://www.googleapis.com/auth/youtube.upload"}, 0); len(p) != 0 {
		t.Fatalf("copy refused: %v", p)
	}
}
