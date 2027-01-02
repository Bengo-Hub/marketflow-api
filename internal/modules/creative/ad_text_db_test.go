package creative

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	"go.uber.org/zap"
)

// An uploaded video has no words and names its product only in the title. The writer is told what the
// product is; when it refuses, the product's own description fills the box instead of nothing.
func TestAdTextOfAnUploadedVideo(t *testing.T) {
	db := openDB(t)
	tid := newTenant(t, db)
	ctx := context.Background()
	s := NewService(db, zap.NewNop())
	b := db.CreativeBrief.Create().SetTenantID(tid).SetTitle("toothgel").SetMetadata(map[string]any{"source": SourceUpload}).SaveX(ctx)
	v := db.CreativeVersion.Create().SetTenantID(tid).SetBriefID(b.ID).SetVersionNo(1).SetKind(KindVideo).SetTier("standard").
		SetFormat("1080x1920").SetStatus(StatusReady).SetMetadata(map[string]any{"source": SourceUpload}).SaveX(ctx)

	answer := http.StatusUnprocessableEntity
	var asked struct{ Form map[string]string }
	ai := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&asked)
		w.WriteHeader(answer)
		_, _ = w.Write([]byte(`{"text":"Fresh breath before school.\nMessage us today."}`))
	}))
	defer ai.Close()
	list := []Offering{{Name: "Bright Toothgel", Description: "Fluoride-free aloe toothgel."}, {Name: "Aloe Vera Gel", Description: "Inner leaf gel."}}
	k := &PostKit{Svc: s, Jobs: NewRenderer(db, ai.URL, "svc-key", zap.NewNop()),
		Search: func(context.Context, uuid.UUID, string, int) ([]Offering, error) { return list, nil }}

	if got := k.AdText(ctx, v); got != "Bright Toothgel\nFluoride-free aloe toothgel." {
		t.Fatalf("refused: %q", got)
	}
	if asked.Form["offer"] != "Bright Toothgel: Fluoride-free aloe toothgel." {
		t.Fatalf("the writer was told %q", asked.Form["offer"])
	}
	answer = http.StatusOK
	v = db.CreativeVersion.GetX(ctx, v.ID)
	if got := k.AdText(ctx, v); got != "Fresh breath before school.\nMessage us today." {
		t.Fatalf("the description must not be kept in place of the writer's text: %q", got)
	}

	// Two products that fit the title are a guess, so none is taken.
	list = append(list, Offering{Name: "Kids Toothgel", Description: "Strawberry toothgel."})
	if name, _ := k.offeringOf(ctx, b); name != "" {
		t.Fatalf("guessed %q", name)
	}
}
