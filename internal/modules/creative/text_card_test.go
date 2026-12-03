package creative

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"go.uber.org/zap"
)

// A post's first line leads the card and the next line goes under it; links and hashtags stay in
// the caption; a long first line is split at its first sentence.
func TestTextCardWords(t *testing.T) {
	h, s := textCardWords("Fresh bread every morning\nBaked at 5 in Kisumu https://x.co/b #bread\n\nOrder on WhatsApp")
	if h != "Fresh bread every morning" || s != "Baked at 5 in Kisumu" {
		t.Fatalf("words %q / %q", h, s)
	}
	long := "Our bakery opens at five. " + strings.Repeat("Every loaf is shaped by hand and baked on stone ", 6)
	h, s = textCardWords(long)
	if h != "Our bakery opens at five." || !strings.HasPrefix(s, "Every loaf") || len([]rune(s)) > maxCopyLen {
		t.Fatalf("long words %q / %q", h, s)
	}
	if h, _ := textCardWords("  #only #tags  "); h != "" {
		t.Fatalf("tags only gave %q", h)
	}
}

// A text card is a free poster version made from the team post: marketflow-ai is asked for a
// text card with the post's words, never a charge, and the card is a picture asset.
func TestTextCardRenders(t *testing.T) {
	db := openDB(t)
	s := NewService(db, zap.NewNop())
	tid := newTenant(t, db)
	ctx := context.Background()
	b := newBrief(t, s, tid)
	meta := map[string]any{"post_seed": map[string]any{"caption": "Fresh bread every morning\nBaked at 5 in Kisumu #bread"}}
	if _, err := db.CreativeBrief.UpdateOneID(b.ID).SetMetadata(meta).Save(ctx); err != nil {
		t.Fatal(err)
	}
	v, err := s.CreateTextCard(ctx, tid, b.ID, TextCardInput{})
	if err != nil {
		t.Fatal(err)
	}
	if v.Kind != KindPoster || v.Copy["headline"] != "Fresh bread every morning" || v.Metadata[MetaTextCard] != true {
		t.Fatalf("card version %+v", v)
	}
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&got)
		vid, _ := got["version_id"].(string)
		_ = json.NewEncoder(w).Encode(map[string]any{"poster": map[string]any{
			"url": "https://media.example.com/" + vid + ".jpg", "key": "k/" + vid + ".jpg", "width": 1080, "height": 1350,
			"route": "text_card", "source_url": "https://media.example.com/" + vid + "-scene.jpg"}, "credits_charged": 0})
	}))
	defer srv.Close()
	NewRenderer(db, srv.URL, "svc-key", zap.NewNop()).render(ctx, v)
	if got["text_card"] != true || got["charge"] != false || got["subline"] != "Baked at 5 in Kisumu" {
		t.Fatalf("ai call %v", got)
	}
	done, err := s.GetVersion(ctx, tid, v.ID)
	if err != nil || done.Status != StatusReady || done.Credits != 0 || len(done.Edges.Assets) != 1 || done.Edges.Assets[0].Kind != AssetImage {
		t.Fatalf("card after render: %v %+v", err, done)
	}
}
