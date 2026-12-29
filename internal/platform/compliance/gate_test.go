package compliance

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	sharedcache "github.com/Bengo-Hub/cache"
)

// reader answers a review by what the words hold: "cure" blocks, "best" is a doubt.
type reader struct {
	mu    sync.Mutex
	calls int
	read  []Line
	err   error
	half  bool // only the rules were read
}

func (f *reader) Review(_ context.Context, _ uuid.UUID, lines []Line, _, _ string) (Verdict, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.read = append(f.read, lines...)
	if f.err != nil {
		return Verdict{}, f.err
	}
	v := Verdict{Status: StatusPass, Full: !f.half, Rules: "r1", Rewrite: map[string]string{}}
	for _, l := range lines {
		switch {
		case strings.Contains(l.Text, "cure"):
			v.Status = StatusBlocked
			v.Findings = append(v.Findings, Finding{Class: "legal", Line: l.Key, Quote: "cure", Reason: "It promises a cure.", Blocks: true})
		case strings.Contains(l.Text, "best"):
			if v.Status == StatusPass {
				v.Status = StatusQuality
			}
			v.Findings = append(v.Findings, Finding{Class: "proof", Line: l.Key, Quote: "best", Reason: "Nothing backs it."})
			v.Rewrite[l.Key] = strings.ReplaceAll(l.Text, "best", "good")
		}
	}
	return v, nil
}

func (f *reader) MediaWords(context.Context, uuid.UUID, string, bool) (Words, error) {
	return Words{Lines: []string{"Half price"}}, f.err
}

func newGate(f *reader) *Gate {
	return &Gate{AI: f, Cache: sharedcache.New(nil, zap.NewNop()), Logger: zap.NewNop(),
		Categories: func(texts ...string) []string {
			if strings.Contains(strings.Join(texts, " "), "shisha") {
				return []string{"tobacco"}
			}
			return nil
		},
		MayOverride: func(context.Context, uuid.UUID) bool { return true }}
}

func check(text string) Check {
	return Check{TenantID: uuid.New(), Subject: "test", Lines: []Line{{Key: "caption", Text: text}}}
}

func TestPass(t *testing.T) {
	ctx := context.Background()
	f := &reader{}
	g := newGate(f)
	if err := g.Pass(ctx, check("Fresh bread every morning")); err != nil {
		t.Fatalf("clean words: %v", err)
	}

	var ref *Refusal
	if err := g.Pass(ctx, check("The cure for diabetes")); !errors.As(err, &ref) || !ref.Blocked() || ref.MayOverride {
		t.Fatalf("a breach: %v %+v", err, ref)
	}
	c := check("The cure for diabetes")
	c.Reason = "my doctor says so"
	if err := g.Pass(ctx, c); !errors.As(err, &ref) {
		t.Fatalf("a reason must not wave a breach through: %v", err)
	}

	if err := g.Pass(ctx, check("The best bread")); !errors.As(err, &ref) || ref.Blocked() || !ref.MayOverride || ref.Rewrite["caption"] != "The good bread" {
		t.Fatalf("a doubt: %v %+v", err, ref)
	}
	if want := `"best": Nothing backs it.`; ref.Error() != want {
		t.Fatalf("sentence %q", ref.Error())
	}
	c = check("The best bread")
	c.Automatic = true
	if err := g.Pass(ctx, c); !errors.As(err, &ref) || ref.MayOverride {
		t.Fatalf("an automatic run must wait: %v %+v", err, ref)
	}
	g.MayOverride = func(context.Context, uuid.UUID) bool { return false }
	c = check("The best bread")
	c.Reason = "we won the award"
	if err := g.Pass(ctx, c); !errors.As(err, &ref) || ref.MayOverride {
		t.Fatalf("a member cannot go ahead: %v %+v", err, ref)
	}

	if err := g.Pass(ctx, check("Fresh shisha tonight")); !errors.As(err, &ref) || !ref.Blocked() || ref.Findings[0].Class != ClassRestricted {
		t.Fatalf("a category nobody may advertise: %v %+v", err, ref)
	}
}

func TestPassWithoutAnAnswer(t *testing.T) {
	ctx := context.Background()
	g := newGate(&reader{err: errors.New("down")})
	if err := g.Pass(ctx, check("Fresh bread")); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("no answer: %v", err)
	}
	// Only the rules were read: enough for a person who looks at it, not for an automatic run.
	g = newGate(&reader{half: true})
	c := check("Fresh bread")
	if err := g.Pass(ctx, c); err != nil {
		t.Fatalf("a person: %v", err)
	}
	c.Automatic = true
	if err := g.Pass(ctx, c); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("an automatic run: %v", err)
	}

	var none *Gate
	if none.On(ctx) || none.Pass(ctx, check("cure")) != nil {
		t.Fatal("no gate checks nothing")
	}
	if g := New(nil, " ", "", nil, nil, zap.NewNop()); g != nil {
		t.Fatal("no address, no gate")
	}
}

func TestCoversOnlyNewContent(t *testing.T) {
	from := time.Date(2026, 12, 29, 0, 0, 0, 0, time.UTC)
	set := from.Format(time.RFC3339)
	if covers(set, from.Add(-time.Second)) || !covers(set, from) || !covers("", from.AddDate(-1, 0, 0)) {
		t.Fatal("content made before the gate is left alone; without a date everything is read")
	}
}

// A person waits only as long as their context; the gate says so in time.
func TestPassStopsWaiting(t *testing.T) {
	block := make(chan struct{})
	defer close(block)
	g := newGate(&reader{})
	g.AI = slow{block}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := g.Pass(ctx, check("Fresh bread")); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("got %v", err)
	}
}

type slow struct{ block chan struct{} }

func (s slow) Review(context.Context, uuid.UUID, []Line, string, string) (Verdict, error) {
	<-s.block
	return Verdict{Status: StatusPass, Full: true}, nil
}

func (s slow) MediaWords(context.Context, uuid.UUID, string, bool) (Words, error) {
	<-s.block
	return Words{}, nil
}

// A long page is read whole, in parts, and one bad part is enough.
func TestLongTextIsReadInParts(t *testing.T) {
	ctx := context.Background()
	f := &reader{}
	g := newGate(f)
	long := strings.Repeat("Mkate mzuri wa kila siku. ", 600) // about 15,600 letters
	c := check(long + "It is the cure.")
	c.Lines = append(c.Lines, Line{Key: "headline", Text: "The best bread"})
	var ref *Refusal
	if err := g.Pass(ctx, c); !errors.As(err, &ref) || !ref.Blocked() {
		t.Fatalf("the end was not read: %v", err)
	}
	if f.calls < 3 || ref.Rewrite["headline"] != "The good bread" || ref.Rewrite["caption"] != "" {
		t.Fatalf("%d calls, rewrite %v", f.calls, ref.Rewrite)
	}
	size := 0
	for _, l := range f.read {
		if len(l.Text) > partText {
			t.Fatalf("a part of %d bytes", len(l.Text))
		}
		size += len(strings.ReplaceAll(l.Text, " ", ""))
	}
	if want := len(strings.ReplaceAll(c.Lines[0].Text+c.Lines[1].Text, " ", "")); size != want {
		t.Fatalf("read %d of %d letters", size, want)
	}

	if err := g.Pass(ctx, check(strings.Repeat("word ", 20000))); !errors.As(err, &ref) || !ref.Blocked() || ref.Findings[0].Line != "length" {
		t.Fatalf("too long: %v %+v", err, ref)
	}
	// Text without a space is cut between letters, never inside one.
	parts, cut := split([]Line{{Key: "x", Text: strings.Repeat("é", partText)}})
	for _, p := range parts {
		for _, l := range p {
			if !strings.HasPrefix(l.Text, "é") || !strings.HasSuffix(l.Text, "é") {
				t.Fatalf("cut inside a letter")
			}
		}
	}
	if len(parts) != 2 || !cut["x"] {
		t.Fatalf("%d parts, cut %v", len(parts), cut)
	}
}

func TestAllowAnswersARefusal(t *testing.T) {
	g := newGate(&reader{})
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/", nil)
	if g.Allow(w, r, check("The best bread")) {
		t.Fatal("let through")
	}
	var out struct {
		Code    string
		Details struct {
			Status      string
			Findings    []Finding
			Rewrite     map[string]string
			MayOverride bool `json:"may_override"`
		}
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if w.Code != http.StatusConflict || out.Code != "compliance_review" || out.Details.Status != StatusQuality ||
		len(out.Details.Findings) != 1 || !out.Details.MayOverride || out.Details.Rewrite["caption"] == "" {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	g.AI = &reader{err: errors.New("down")}
	w = httptest.NewRecorder()
	if g.Allow(w, r, check("Fresh bread")) || w.Code != http.StatusServiceUnavailable {
		t.Fatalf("no answer: %d %s", w.Code, w.Body)
	}
	if w = httptest.NewRecorder(); !(*Gate)(nil).Allow(w, r, check("cure")) || w.Body.Len() != 0 {
		t.Fatal("no gate checks nothing")
	}
}

func TestWordsOfPagesAndLists(t *testing.T) {
	got := HTML("page", `<style>p{color:red}</style><h1>Hot&nbsp;bread</h1><p>Every&amp;all<br>morning</p><script>bad()</script>`)
	if len(got) != 1 || got[0].Text != "Hot bread Every&all morning" {
		t.Fatalf("%+v", got)
	}
	if HTML("page", " <div></div> ") != nil {
		t.Fatal("an empty page has no words")
	}
	lines := Each("message", []map[string]any{{"subject": "Hi", "body": " Karibu ", "delay_hours": 2.0}, {"body": ""}, {"body": "Bye"}}, "subject", "body")
	want := []Line{{"message 1 subject", "Hi"}, {"message 1 body", "Karibu"}, {"message 3 body", "Bye"}}
	if len(lines) != 3 || lines[0] != want[0] || lines[1] != want[1] || lines[2] != want[2] {
		t.Fatalf("%+v", lines)
	}
	if !Same(want, []Line{want[2], want[0], {"empty", " "}, want[1]}) || Same(want, want[:2]) {
		t.Fatal("Same looks at the words, not their order")
	}
}
