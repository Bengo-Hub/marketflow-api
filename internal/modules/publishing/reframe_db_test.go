package publishing

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/bengobox/marketflow-api/internal/ent/creativeasset"
	"github.com/bengobox/marketflow-api/internal/ent/creativebrief"
	"github.com/bengobox/marketflow-api/internal/ent/creativeversion"
	"github.com/bengobox/marketflow-api/internal/ent/serviceconfig"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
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
		_, _ = db.ServiceConfig.Delete().Where(serviceconfig.TenantID(tid)).Exec(ctx)
		_ = db.Tenant.DeleteOneID(tid).Exec(ctx)
	})
	// The tenant's encode profile goes with the request (service_config media.encode).
	db.ServiceConfig.Create().SetTenantID(tid).SetConfigKey(svcconfig.MediaEncodeKey).SetConfigValue(`{"crf":24,"preset":"medium"}`).ExecX(ctx)
	b := db.CreativeBrief.Create().SetTenantID(tid).SetTitle("t").SaveX(ctx)
	v := db.CreativeVersion.Create().SetTenantID(tid).SetBriefID(b.ID).SetVersionNo(1).SetKind("video_ad").SetFormat("1920x1080").SetStatus("approved").SaveX(ctx)
	src := db.CreativeAsset.Create().SetTenantID(tid).SetVersionID(v.ID).SetKind("video").SetStorageKey("k/" + v.ID.String()).
		SetURL("https://media.example/marketflow/" + tid.String() + "/v.mp4").SetBytes(10 << 20).SetDurationMs(30000).
		SetWidth(1920).SetHeight(1080).SetMetadata(map[string]any{"fps": 30.0}).SaveX(ctx)

	// marketflow-ai's job protocol: no job yet (404), then the first start answers running (202),
	// the next read answers done (200) with the file.
	var calls, starts atomic.Int32
	var got map[string]any
	result := map[string]any{"url": "https://media.example/" + v.ID.String() + "-1080x1920.mp4",
		"key": "k/" + v.ID.String() + "-1080x1920.mp4", "bytes": 12 << 20, "width": 1080, "height": 1920, "sha256": "abc"}
	ai := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Header.Get("X-API-Key") != "svc" {
			http.Error(w, `{"error":"bad key"}`, http.StatusUnauthorized)
			return
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/internal/creative/jobs/"+v.ID.String()+":reframe:1080x1920":
			if starts.Load() == 0 {
				http.Error(w, `{"error":"no job"}`, http.StatusNotFound)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"status": "done", "result": result, "attempt": 1})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/internal/creative/reframe":
			starts.Add(1)
			_ = json.NewDecoder(r.Body).Decode(&got)
			w.WriteHeader(http.StatusAccepted)
			_ = json.NewEncoder(w).Encode(map[string]any{"status": "running", "attempt": 1})
		default:
			http.Error(w, `{"error":"bad call"}`, http.StatusBadRequest)
		}
	}))
	defer ai.Close()

	rf := &EntReframer{DB: db, AIURL: ai.URL, ServiceKey: "svc"}
	if _, _, err := rf.Vertical(ctx, tid.String(), src.ID.String()); !errors.Is(err, ErrReframePending) {
		t.Fatalf("first call must start the job and wait: %v", err)
	}
	video, id, err := rf.Vertical(ctx, tid.String(), src.ID.String())
	if err != nil {
		t.Fatal(err)
	}
	if video.Width != 1080 || video.Height != 1920 || video.DurationMS != 30000 || video.FPS != 30 || video.Bytes != 12<<20 {
		t.Fatalf("copy = %+v", video)
	}
	enc, _ := got["encode"].(map[string]any)
	if got["format"] != VerticalFormat || got["version_id"] != v.ID.String() || got["source_url"] != src.URL ||
		enc["crf"] != 24.0 || enc["preset"] != "medium" {
		t.Fatalf("request = %v", got)
	}
	before := calls.Load()
	again, id2, err := rf.Vertical(ctx, tid.String(), src.ID.String())
	if err != nil || id2 != id || again.URL != video.URL || calls.Load() != before || starts.Load() != 1 {
		t.Fatalf("second call: err=%v id=%s/%s calls=%d", err, id, id2, calls.Load())
	}
	// Another tenant cannot reach this video.
	if _, _, err := rf.Vertical(ctx, uuid.NewString(), src.ID.String()); err == nil {
		t.Fatal("another tenant got the copy")
	}
}
