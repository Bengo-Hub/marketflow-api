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
