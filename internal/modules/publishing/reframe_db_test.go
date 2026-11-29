package publishing

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/bengobox/marketflow-api/internal/ent/creativeasset"
	"github.com/bengobox/marketflow-api/internal/ent/creativebrief"
	"github.com/bengobox/marketflow-api/internal/ent/creativeversion"
	"github.com/google/uuid"
)

// The first post of a landscape ad to a vertical platform makes its 9:16 copy through
// marketflow-ai and stores it as a rendition; later posts reuse it without another encode.
func TestEntReframerMakesOnceThenReuses(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	tid := uuid.New()
	db.Tenant.Create().SetID(tid).SetName("reframe " + tid.String()).SetSlug("reframe-" + tid.String()).ExecX(ctx)
	t.Cleanup(func() {
		_, _ = db.CreativeAsset.Delete().Where(creativeasset.TenantID(tid)).Exec(ctx)
		_, _ = db.CreativeVersion.Delete().Where(creativeversion.TenantID(tid)).Exec(ctx)
		_, _ = db.CreativeBrief.Delete().Where(creativebrief.TenantID(tid)).Exec(ctx)
		_ = db.Tenant.DeleteOneID(tid).Exec(ctx)
	})
	b := db.CreativeBrief.Create().SetTenantID(tid).SetTitle("t").SaveX(ctx)
	v := db.CreativeVersion.Create().SetTenantID(tid).SetBriefID(b.ID).SetVersionNo(1).SetKind("video_ad").SetFormat("1920x1080").SetStatus("approved").SaveX(ctx)
	src := db.CreativeAsset.Create().SetTenantID(tid).SetVersionID(v.ID).SetKind("video").SetStorageKey("k/" + v.ID.String()).
		SetURL("https://media.example/marketflow/" + tid.String() + "/v.mp4").SetBytes(10 << 20).SetDurationMs(30000).
		SetWidth(1920).SetHeight(1080).SetMetadata(map[string]any{"fps": 30.0}).SaveX(ctx)

	var calls atomic.Int32
	var got map[string]string
	ai := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path != "/api/v1/internal/creative/reframe" || r.Header.Get("X-API-Key") != "svc" {
			http.Error(w, `{"error":"bad call"}`, http.StatusBadRequest)
			return
		}
		_ = json.NewDecoder(r.Body).Decode(&got)
		_ = json.NewEncoder(w).Encode(map[string]any{"url": "https://media.example/" + v.ID.String() + "-1080x1920.mp4",
			"key": "k/" + v.ID.String() + "-1080x1920.mp4", "bytes": 12 << 20, "width": 1080, "height": 1920, "sha256": "abc"})
	}))
	defer ai.Close()

	rf := &EntReframer{DB: db, AIURL: ai.URL, ServiceKey: "svc"}
	video, id, err := rf.Vertical(ctx, tid.String(), src.ID.String())
	if err != nil {
		t.Fatal(err)
	}
	if video.Width != 1080 || video.Height != 1920 || video.DurationMS != 30000 || video.FPS != 30 || video.Bytes != 12<<20 {
		t.Fatalf("copy = %+v", video)
	}
	if got["format"] != VerticalFormat || got["version_id"] != v.ID.String() || got["source_url"] != src.URL {
		t.Fatalf("request = %v", got)
	}
	again, id2, err := rf.Vertical(ctx, tid.String(), src.ID.String())
	if err != nil || id2 != id || again.URL != video.URL || calls.Load() != 1 {
		t.Fatalf("second call: err=%v id=%s/%s calls=%d", err, id, id2, calls.Load())
	}
	// Another tenant cannot reach this video.
	if _, _, err := rf.Vertical(ctx, uuid.NewString(), src.ID.String()); err == nil {
		t.Fatal("another tenant got the copy")
	}
}
