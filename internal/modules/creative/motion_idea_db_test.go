package creative

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"go.uber.org/zap"
)

// An uploaded poster has no picture without its words, so "Make it move" always refused it. It moves
// as it is now: the box starts with a movement written from the poster, the poster is read once, and
// its words, logo and products go along as parts to keep, with nothing laid over them.
func TestUploadedPosterMoves(t *testing.T) {
	db := openDB(t)
	tid := newTenant(t, db)
	ctx := context.Background()
	s := NewService(db, zap.NewNop())

	b := db.CreativeBrief.Create().SetTenantID(tid).SetTitle("Personal care pack").SetMetadata(map[string]any{"source": SourceUpload}).SaveX(ctx)
	v := db.CreativeVersion.Create().SetTenantID(tid).SetBriefID(b.ID).SetVersionNo(1).SetKind(KindPoster).SetTier("standard").
		SetFormat("1920x1080").SetStatus(StatusReady).SetCopy(map[string]any{"headline": "Personal care pack"}).
		SetMetadata(map[string]any{"source": SourceUpload}).SaveX(ctx)
	img := "https://media.example.com/" + v.ID.String() + ".jpg"
	db.CreativeAsset.Create().SetTenantID(tid).SetVersionID(v.ID).SetKind(AssetImage).SetStorageKey("p/" + v.ID.String()).
		SetURL(img).SetExpiresAt(time.Now().Add(DraftTTL)).SaveX(ctx)

	reads, answer := 0, http.StatusBadGateway
	var asked map[string]any
	ai := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/internal/creative/motion-idea" {
			http.NotFound(w, r)
			return
		}
		reads++
		_ = json.NewDecoder(r.Body).Decode(&asked)
		w.WriteHeader(answer)
		_, _ = w.Write([]byte(`{"motion":"Aloe gel drips slowly beside the tube.","keep":[{"what":"logo","x0":0.1,"y0":0,"x1":0.3,"y1":0.1}],"model":"m","cost_usd":0.001}`))
	}))
	defer ai.Close()
	kit := &PostKit{Svc: s, Jobs: NewRenderer(db, ai.URL, "svc-key", zap.NewNop())}

	if _, err := kit.MotionIdea(ctx, tid, v.ID); !errors.Is(err, ErrNoMotionIdea) {
		t.Fatalf("an unread poster: %v", err)
	}
	answer = http.StatusOK
	for range 2 {
		idea, err := kit.MotionIdea(ctx, tid, v.ID)
		if err != nil || idea.Prompt != "Aloe gel drips slowly beside the tube." || idea.Seconds != 10 || !idea.KeepsWords {
			t.Fatalf("idea %+v %v", idea, err)
		}
	}
	if reads != 2 || asked["image_url"] != img || asked["tenant_id"] != tid.String() || asked["offering"] == nil {
		t.Fatalf("the poster is read once after the failed try: %d reads, asked %v", reads, asked)
	}

	mv, err := s.CreateMotion(ctx, tid, v.ID, MotionInput{Prompt: "Leaves sway", Seconds: 10})
	if err != nil {
		t.Fatal(err)
	}
	clips := &fakeJobs{jobs: map[string]string{}, tenant: tid.String()}
	NewRenderer(db, clips.server(t, "svc-key").URL, "svc-key", zap.NewNop()).Tick(ctx)
	if len(clips.started) != 1 {
		t.Fatalf("clip starts: %d", len(clips.started))
	}
	sent := clips.started[0]
	keep, _ := sent["keep"].([]any)
	if sent["version_id"] != mv.ID.String() || sent["scene_url"] != img || sent["finished"] != true || len(keep) != 1 ||
		sent["prompt"] != "Leaves sway" || sent["headline"] != nil || sent["logo_url"] != nil {
		t.Fatalf("clip call: %v", sent)
	}

	// Its words are part of the picture, so new words still need a new poster.
	if _, err := s.Revise(ctx, tid, v.ID, ReviseInput{Headline: ptr("x")}); !errors.Is(err, ErrConflict) {
		t.Fatalf("revise: %v", err)
	}
	// A poster made here keeps its own scene and words.
	own := finishedPoster(t, s, tid, newBrief(t, s, tid))
	if idea, err := kit.MotionIdea(ctx, tid, own.ID); err != nil || idea.KeepsWords || idea.Seconds != 5 {
		t.Fatalf("own poster: %+v %v", idea, err)
	}
	if mv, err := s.CreateMotion(ctx, tid, own.ID, MotionInput{}); err != nil || mv.Metadata["finished"] != nil {
		t.Fatalf("own poster: %+v %v", mv, err)
	}
}
