package creative

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"go.uber.org/zap"
)

// marketflow-ai refuses a poster whose words fail the marketing-laws review: the version fails
// with the plain message, keeps the honest lines and is never retried or charged.
func TestRendererKeepsCopyReview(t *testing.T) {
	db := openDB(t)
	s := NewService(db, zap.NewNop())
	tid := newTenant(t, db)
	ctx := context.Background()
	b := newBrief(t, s, tid)
	v, err := s.CreateVersion(ctx, tid, b.ID, VersionInput{Prompt: "jar on linen", Headline: "Cures eczema in 3 days", CTA: "Order on WhatsApp"})
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnprocessableEntity)
		_, _ = w.Write([]byte(`{"code":"copy_review","error":"Before I make this poster: \"Cures eczema\" is a medical claim. Try: Soft, calm skin. Nothing was charged.","claim":"Cures eczema","honest":{"headline":"Soft, calm skin"}}`))
	}))
	defer srv.Close()
	r := NewRenderer(db, srv.URL, "svc-key", zap.NewNop())
	// Rendered directly, not by Tick, so other tests' queued rows never reach this server.
	r.render(ctx, v)
	if calls != 1 {
		t.Fatalf("ai calls: %d", calls)
	}

	got, err := s.GetVersion(ctx, tid, v.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != StatusFailed || !strings.Contains(got.Error, "Cures eczema") || !strings.Contains(got.Error, "Nothing was charged") {
		t.Fatalf("status %s error %q", got.Status, got.Error)
	}
	cr, _ := got.Metadata[MetaCopyReview].(map[string]any)
	honest, _ := cr["honest"].(map[string]any)
	if cr["claim"] != "Cures eczema" || honest["headline"] != "Soft, calm skin" {
		t.Fatalf("copy review kept: %v", got.Metadata[MetaCopyReview])
	}
	if got.Credits != 0 {
		t.Fatalf("charged %d", got.Credits)
	}
}
