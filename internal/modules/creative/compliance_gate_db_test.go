package creative

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/auditlog"
	"github.com/bengobox/marketflow-api/internal/platform/compliance"
)

// wordReader blocks "cure", doubts "best" and reads words from files.
type wordReader struct {
	lines []compliance.Line
	facts string
	files []string
	words []string
	err   error
}

func (f *wordReader) Review(_ context.Context, _ uuid.UUID, lines []compliance.Line, offering, facts string) (compliance.Verdict, error) {
	f.lines, f.facts = append(f.lines, lines...), offering+"|"+facts
	v := compliance.Verdict{Status: compliance.StatusPass, Full: true}
	for _, l := range lines {
		if strings.Contains(l.Text, "cure") {
			return compliance.Verdict{Status: compliance.StatusBlocked, Full: true, Findings: []compliance.Finding{
				{Class: "legal", Line: l.Key, Quote: "cure", Reason: "It promises a cure.", Blocks: true}}}, f.err
		}
		if strings.Contains(l.Text, "best") {
			v = compliance.Verdict{Status: compliance.StatusQuality, Full: true, Findings: []compliance.Finding{
				{Class: "proof", Line: l.Key, Quote: "best", Reason: "Nothing backs it."}}}
		}
	}
	return v, f.err
}

func (f *wordReader) MediaWords(_ context.Context, _ uuid.UUID, link string, _ bool) (compliance.Words, error) {
	f.files = append(f.files, link)
	return compliance.Words{Lines: f.words}, f.err
}

// gated is a Studio with the gate on for everything, whatever this database's settings say.
func gated(t *testing.T, r compliance.Reviewer) (*Service, uuid.UUID) {
	t.Helper()
	db := openDB(t)
	tid := newTenant(t, db)
	t.Cleanup(func() { _, _ = db.AuditLog.Delete().Where(auditlog.TenantID(tid)).Exec(context.Background()) })
	g := &compliance.Gate{DB: db, AI: r, Logger: zap.NewNop(), MayOverride: func(context.Context, uuid.UUID) bool { return true }}
	return NewService(db, zap.NewNop()).WithCompliance(g), tid
}

// finished is a version waiting for review. It is dated ahead, so a gate_from in this database never
// leaves it out.
func finished(t *testing.T, s *Service, tid uuid.UUID, kind string, words, meta map[string]any) *ent.CreativeVersion {
	t.Helper()
	ctx := context.Background()
	b := newBrief(t, s, tid)
	v := s.db.CreativeVersion.Create().SetTenantID(tid).SetBriefID(b.ID).SetVersionNo(1).SetKind(kind).SetTier("standard").
		SetFormat("1080x1080").SetStatus(StatusReady).SetCopy(words).SetMetadata(meta).SetCreatedAt(time.Now().AddDate(1, 0, 0)).SaveX(ctx)
	asset := AssetImage
	if kind != KindPoster {
		asset = AssetVideo
	}
	s.db.CreativeAsset.Create().SetTenantID(tid).SetVersionID(v.ID).SetKind(asset).SetStorageKey("k/" + v.ID.String()).
		SetURL("https://media.example.com/" + v.ID.String()).SaveX(ctx)
	return v
}

func TestApprovePassesTheGate(t *testing.T) {
	r := &wordReader{}
	s, tid := gated(t, r)
	ctx := context.Background()
	me := uuid.New()

	bad := finished(t, s, tid, KindPoster, map[string]any{"headline": "The cure for dry skin"}, map[string]any{})
	var ref *compliance.Refusal
	if _, err := s.ApproveWithReason(ctx, tid, bad.ID, &me, "it is a cure, I promise"); !errors.As(err, &ref) || !ref.Blocked() {
		t.Fatalf("a breach: %v", err)
	}
	if got := s.db.CreativeVersion.GetX(ctx, bad.ID); got.Status != StatusReady {
		t.Fatalf("a refused ad is %s", got.Status)
	}
	if !strings.Contains(r.facts, "Shea butter 250g") {
		t.Fatalf("the offering must back the words: %q", r.facts)
	}

	doubt := finished(t, s, tid, KindPoster, map[string]any{"headline": "The best shea butter"}, map[string]any{})
	if _, err := s.Approve(ctx, tid, doubt.ID, &me); !errors.As(err, &ref) || ref.Blocked() || !ref.MayOverride {
		t.Fatalf("a doubt: %v", err)
	}
	if _, err := s.ApproveFromWhatsApp(ctx, tid, doubt.ID, me); !errors.As(err, &ref) {
		t.Fatalf("whatsapp: %v", err)
	}
	if _, err := s.ApproveAfterVeto(ctx, tid, doubt.ID); !errors.As(err, &ref) || ref.MayOverride {
		t.Fatalf("nobody watches the end of a window: %v", err)
	}
	got, err := s.ApproveWithReason(ctx, tid, doubt.ID, &me, "We won the Nakuru fair award")
	if err != nil || got.Status != StatusApproved {
		t.Fatalf("with a reason: %v", err)
	}
	row := s.db.AuditLog.Query().Where(auditlog.TenantID(tid), auditlog.Event(compliance.EventOverride)).OnlyX(ctx)
	if row.Payload["reason"] != "We won the Nakuru fair award" || row.SubjectID == nil || *row.SubjectID != doubt.ID {
		t.Fatalf("audit %+v", row)
	}
}

// Nothing is approved unread while nobody can read it; without a gate nothing is checked.
func TestApproveWaitsForAnAnswer(t *testing.T) {
	r := &wordReader{err: errors.New("down")}
	s, tid := gated(t, r)
	ctx := context.Background()
	v := finished(t, s, tid, KindPoster, map[string]any{"headline": "Soft skin"}, map[string]any{})
	if _, err := s.Approve(ctx, tid, v.ID, nil); !errors.Is(err, compliance.ErrUnavailable) {
		t.Fatalf("no answer: %v", err)
	}
	if err := s.CheckApproval(ctx, tid, v.ID, uuid.New()); !errors.Is(err, compliance.ErrUnavailable) {
		t.Fatalf("asked before the charge: %v", err)
	}
	// Turning a draft down needs no reading.
	if _, err := s.Discard(ctx, tid, v.ID); err != nil {
		t.Fatalf("discard: %v", err)
	}
	s.gate = nil
	v = finished(t, s, tid, KindPoster, map[string]any{"headline": "The cure"}, map[string]any{})
	if _, err := s.Approve(ctx, tid, v.ID, nil); err != nil {
		t.Fatalf("no gate: %v", err)
	}
}

// Nobody typed what an upload says, so the file itself is read; the same goes for the clip made from
// one. A poster made here is known by its copy.
func TestUploadsAreReadFromTheFile(t *testing.T) {
	ctx := context.Background()
	for name, c := range map[string]struct {
		kind string
		meta map[string]any
		read bool
	}{
		"an uploaded poster": {KindPoster, map[string]any{"source": SourceUpload}, true},
		"an uploaded video":  {KindVideo, map[string]any{"source": SourceUpload}, true},
		"a moving upload":    {KindVideo, map[string]any{"finished": true}, true},
		"made in the Studio": {KindVideo, map[string]any{}, false},
	} {
		r := &wordReader{words: []string{"Forever", "The cure for back pain"}}
		s, tid := gated(t, r)
		v := finished(t, s, tid, c.kind, map[string]any{}, c.meta)
		_, err := s.Approve(ctx, tid, v.ID, nil)
		var ref *compliance.Refusal
		if c.read && (!errors.As(err, &ref) || ref.Findings[0].Line != "text 2 in the file" || len(r.files) != 1) {
			t.Errorf("%s: %v, files %v", name, err, r.files)
		}
		if !c.read && (err != nil || len(r.files) != 0) {
			t.Errorf("%s: %v, files %v", name, err, r.files)
		}
	}
}

func TestCheckCaptionAndPosting(t *testing.T) {
	r := &wordReader{}
	s, tid := gated(t, r)
	ctx := context.Background()
	v := finished(t, s, tid, KindVideoAd, map[string]any{"end_card": map[string]any{"headline": "Soft skin", "cta": "Order now"}}, map[string]any{})
	var ref *compliance.Refusal
	if err := s.CheckCaption(ctx, tid, v.ID, nil, "The best butter", ""); !errors.As(err, &ref) || !ref.MayOverride {
		t.Fatalf("caption: %v", err)
	}
	if err := s.CheckCaption(ctx, uuid.New(), v.ID, nil, "Fresh butter", ""); err != nil || r.facts != "|" {
		t.Fatalf("another business's ad has no facts here: %v %q", err, r.facts)
	}
	if err := s.CheckCaption(ctx, tid, v.ID, nil, "  ", ""); err != nil {
		t.Fatalf("no caption: %v", err)
	}
	r.lines = nil
	if err := s.CheckForPosting(ctx, v, "The best butter"); !errors.As(err, &ref) || ref.MayOverride {
		t.Fatalf("posting: %v", err)
	}
	if len(r.lines) != 3 || r.lines[0].Key != "end card headline" || r.lines[2].Key != "caption" {
		t.Fatalf("read %+v", r.lines)
	}
}

// The route takes the reason in an optional body and answers a refusal with its findings.
func TestApproveRouteAnswersTheGate(t *testing.T) {
	s, tid := gated(t, &wordReader{})
	h := NewHandler(s, nil, nil, zap.NewNop())
	router := chi.NewRouter()
	router.Post("/versions/{id}/approve", h.Approve)
	v := finished(t, s, tid, KindPoster, map[string]any{"headline": "The best shea butter"}, map[string]any{})
	call := func(body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "/versions/"+v.ID.String()+"/approve", strings.NewReader(body))
		r.Header.Set("X-Tenant-ID", tid.String())
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r)
		return w
	}
	if w := call(""); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), `"code":"compliance_review"`) ||
		!strings.Contains(w.Body.String(), `"may_override":true`) {
		t.Fatalf("refusal: %d %s", w.Code, w.Body)
	}
	if w := call(`{"override_reason":`); w.Code != http.StatusBadRequest {
		t.Fatalf("broken body: %d", w.Code)
	}
	if w := call(`{"override_reason":"We won the award"}`); w.Code != http.StatusOK {
		t.Fatalf("with a reason: %d %s", w.Code, w.Body)
	}
}

func TestCopyLines(t *testing.T) {
	got := copyLines(map[string]any{"headline": "Soft skin", "price": " KES 900 ", "points": []any{"Pure", ""}, "prompt": "a wooden table",
		"end_card": map[string]any{"headline": "Order today"}})
	want := []compliance.Line{{Key: "headline", Text: "Soft skin"}, {Key: "price", Text: "KES 900"}, {Key: "point 1", Text: "Pure"},
		{Key: "end card headline", Text: "Order today"}}
	if len(got) != len(want) {
		t.Fatalf("%+v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("line %d: %+v", i, got[i])
		}
	}
}
