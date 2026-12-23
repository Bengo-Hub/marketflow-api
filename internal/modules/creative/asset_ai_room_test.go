package creative

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/modules/brandimages"
)

// roomStore is a picture library with room for a set number of photos.
type roomStore struct {
	fakeAIStore
	room int
}

func (r *roomStore) PhotoRoom(context.Context, uuid.UUID) (int, bool) { return r.room, true }

// Pictures made with AI are asked for only up to the library's room: a full library never pays
// for pictures it then throws away (hadia, 2026-12-05: 20 credits for 4 pictures not kept).
func TestMakeAIAsksOnlyForWhatTheLibraryKeeps(t *testing.T) {
	calls, asked := 0, 0
	ai := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		var c picturesCall
		_ = json.NewDecoder(r.Body).Decode(&c)
		asked = len(c.Prompts)
		var pics []map[string]any
		for i, p := range c.Prompts {
			pics = append(pics, map[string]any{"index": i, "prompt": p, "jpeg_base64": base64.StdEncoding.EncodeToString([]byte("jpeg"))})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"pictures": pics, "credits_charged": 5 * len(pics)})
	}))
	defer ai.Close()
	prompts := []string{"a", "b", "c", "d"}

	full := &roomStore{room: 0}
	m := NewAIPictureMaker(nil, full, nil, ai.URL, "k", zap.NewNop())
	job := &AIPictureJob{JobID: uuid.NewString()}
	note := m.makeAI(context.Background(), uuid.New(), job, pictureBrief{Name: "x"}, prompts, nil)
	if calls != 0 || job.Credits != 0 || !strings.Contains(note, "library is full") {
		t.Fatalf("full library: %d calls, %d credits, note %q; want no call and nothing charged", calls, job.Credits, note)
	}

	two := &roomStore{room: 2}
	m = NewAIPictureMaker(nil, two, nil, ai.URL, "k", zap.NewNop())
	job = &AIPictureJob{JobID: uuid.NewString()}
	m.makeAI(context.Background(), uuid.New(), job, pictureBrief{Name: "x"}, prompts, nil)
	if asked != 2 || job.Credits != 10 || job.Made != 2 {
		t.Fatalf("room for 2: asked %d, charged %d, made %d; want 2, 10, 2", asked, job.Credits, job.Made)
	}
}

// fillingStore is a library that fills up after keeps photos, as when the owner uploads photos
// while the pictures are being made.
type fillingStore struct {
	roomStore
	keeps int
}

func (f *fillingStore) AddMadeWithAI(ctx context.Context, tenantID uuid.UUID, data []byte, o brandimages.AIOrigin) (brandimages.View, error) {
	if f.keeps == 0 {
		return brandimages.View{}, brandimages.ErrFull
	}
	f.keeps--
	return f.fakeAIStore.AddMadeWithAI(ctx, tenantID, data, o)
}

// The library passed the room check, then filled while the pictures were made: the pictures not
// kept get their credits back, by their own index, and the job counts only what it kept.
func TestPicturesNotKeptAreRefunded(t *testing.T) {
	var refunds []string
	ai := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/refund") {
			refunds = append(refunds, r.URL.Path)
			_ = json.NewEncoder(w).Encode(map[string]string{"status": "refunded"})
			return
		}
		var c picturesCall
		_ = json.NewDecoder(r.Body).Decode(&c)
		var pics []map[string]any
		for i, p := range c.Prompts {
			pics = append(pics, map[string]any{"index": i, "prompt": p, "credits": 5, "jpeg_base64": base64.StdEncoding.EncodeToString([]byte("jpeg"))})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"pictures": pics, "credits_charged": 5 * len(pics)})
	}))
	defer ai.Close()

	store := &fillingStore{roomStore: roomStore{room: 4}, keeps: 1}
	m := NewAIPictureMaker(nil, store, nil, ai.URL, "k", zap.NewNop())
	job := &AIPictureJob{JobID: uuid.NewString()}
	note := m.makeAI(context.Background(), uuid.New(), job, pictureBrief{Name: "x"}, []string{"a", "b", "c"}, nil)
	if job.Made != 1 || job.Credits != 5 || len(refunds) != 2 {
		t.Fatalf("made %d, credits %d, refunds %v; want 1 kept, 5 credits, 2 refunds", job.Made, job.Credits, refunds)
	}
	for i, want := range []string{"/pictures/" + job.JobID + "/1/refund", "/pictures/" + job.JobID + "/2/refund"} {
		if !strings.HasSuffix(refunds[i], want) {
			t.Errorf("refund %d = %s, want ...%s", i, refunds[i], want)
		}
	}
	if !strings.Contains(note, "1 of 3") || !strings.Contains(note, "returned") {
		t.Errorf("note %q", note)
	}

	// Nothing kept and the refund refused: the note never claims the credits came back.
	refused := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/refund") {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"pictures": []map[string]any{{"index": 0, "credits": 5, "jpeg_base64": base64.StdEncoding.EncodeToString([]byte("jpeg"))}}, "credits_charged": 5})
	}))
	defer refused.Close()
	m = NewAIPictureMaker(nil, &fillingStore{roomStore: roomStore{room: 1}}, nil, refused.URL, "k", zap.NewNop())
	job = &AIPictureJob{JobID: uuid.NewString()}
	note = m.makeAI(context.Background(), uuid.New(), job, pictureBrief{Name: "x"}, []string{"a"}, nil)
	if job.Credits != 5 || strings.Contains(note, "returned") || !strings.Contains(note, "library is full") {
		t.Fatalf("refused refund: credits %d, note %q", job.Credits, note)
	}
}
