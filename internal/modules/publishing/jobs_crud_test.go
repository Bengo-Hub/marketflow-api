package publishing

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"
)

func crudRouter(h *Handler) http.Handler {
	r := chi.NewRouter()
	r.Get("/jobs", h.List)
	r.Patch("/jobs/{id}", h.Update)
	r.Delete("/jobs/{id}", h.Delete)
	return r
}

func crudCall(h *Handler, tenant uuid.UUID, method, path, body string) (int, map[string]any) {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("X-Tenant-ID", tenant.String())
	w := httptest.NewRecorder()
	crudRouter(h).ServeHTTP(w, req)
	var out map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return w.Code, out
}

// sibling adds another job to row's tenant.
func sibling(t *testing.T, db *ent.Client, row *ent.PublishJob, platform, status, caption string, at time.Time) *ent.PublishJob {
	t.Helper()
	asset, account := uuid.New(), uuid.New()
	return db.PublishJob.Create().SetTenantID(row.TenantID).SetAssetID(asset).SetConnectedAccountID(account).
		SetPlatform(platform).SetStatus(status).SetScheduledAt(at).SetCaption(caption).
		SetDedupeKey(asset.String() + ":" + account.String()).SaveX(context.Background())
}

func TestListPageFiltersAndTotals(t *testing.T) {
	db := openTestDB(t)
	h := &Handler{Store: &EntStore{DB: db}, Logger: zap.NewNop()}
	now := time.Now().UTC().Truncate(time.Second)
	first := seedJob(t, db, StatusPublished, now.Add(-3*time.Hour))
	sibling(t, db, first, TikTok, StatusPublished, "Digitika kids", now.Add(-2*time.Hour))
	sibling(t, db, first, TikTok, StatusFailed, "Holiday camp", now.Add(-time.Hour))
	win := "&from=" + now.Add(-24*time.Hour).Format(time.RFC3339) + "&to=" + now.Format(time.RFC3339)

	code, body := crudCall(h, first.TenantID, http.MethodGet, "/jobs?page=1&limit=2&order=desc"+win, "")
	if code != http.StatusOK || body["total"].(float64) != 3 || len(body["data"].([]any)) != 2 || body["hasMore"] != true {
		t.Fatalf("page 1: %d %v", code, body)
	}
	if got := body["data"].([]any)[0].(map[string]any)["status"]; got != StatusFailed {
		t.Fatalf("desc order should start with the newest, got %v", got)
	}
	_, body = crudCall(h, first.TenantID, http.MethodGet, "/jobs?page=1&platform=tiktok&q=DIGITIKA"+win, "")
	if body["total"].(float64) != 1 {
		t.Fatalf("platform + caption filter: %v", body)
	}
	_, body = crudCall(h, first.TenantID, http.MethodGet, "/jobs?page=1&status=failed,published&platform=tiktok"+win, "")
	if body["total"].(float64) != 2 {
		t.Fatalf("status list filter: %v", body)
	}
	if c := body["counts"].(map[string]any); c["failed"].(float64) != 1 || c["published"].(float64) != 1 {
		t.Fatalf("counts ignore the status filter and keep the rest: %v", c)
	}
	// Another tenant sees none of them.
	_, body = crudCall(h, uuid.New(), http.MethodGet, "/jobs?page=1"+win, "")
	if body["total"].(float64) != 0 {
		t.Fatalf("tenant leak: %v", body)
	}
}

func TestUpdateCaptionOnlyBeforeItStarts(t *testing.T) {
	db := openTestDB(t)
	h := &Handler{Store: &EntStore{DB: db}, Logger: zap.NewNop()}
	pending := seedJob(t, db, StatusPending, time.Now().Add(time.Hour).Truncate(time.Second))
	code, body := crudCall(h, pending.TenantID, http.MethodPatch, "/jobs/"+pending.ID.String(), `{"caption":"  New words  "}`)
	if code != http.StatusOK || body["caption"] != "New words" {
		t.Fatalf("edit pending: %d %v", code, body)
	}
	done := seedJob(t, db, StatusPublished, time.Now().Add(-time.Hour).Truncate(time.Second))
	if code, _ := crudCall(h, done.TenantID, http.MethodPatch, "/jobs/"+done.ID.String(), `{"caption":"x"}`); code != http.StatusConflict {
		t.Fatalf("edit published = %d, want 409", code)
	}
	if code, _ := crudCall(h, pending.TenantID, http.MethodPatch, "/jobs/"+pending.ID.String(), `{}`); code != http.StatusBadRequest {
		t.Fatalf("no caption = %d, want 400", code)
	}
}

func TestDeleteRemovesTheRecordButNotMidUpload(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	var checked uuid.UUID
	h := &Handler{Store: &EntStore{DB: db}, Logger: zap.NewNop(),
		OnAssetCheck: func(_ context.Context, id uuid.UUID) error { checked = id; return nil }}

	row := seedJob(t, db, StatusPublished, time.Now().Add(-time.Hour).Truncate(time.Second))
	if code, _ := crudCall(h, uuid.New(), http.MethodDelete, "/jobs/"+row.ID.String(), ""); code != http.StatusNotFound {
		t.Fatalf("other tenant delete = %d, want 404", code)
	}
	if code, _ := crudCall(h, row.TenantID, http.MethodDelete, "/jobs/"+row.ID.String(), ""); code != http.StatusNoContent {
		t.Fatalf("delete = %d", code)
	}
	if n := db.PublishJob.Query().CountX(ctx); n > 0 {
		if exists, _ := db.PublishJob.Get(ctx, row.ID); exists != nil {
			t.Fatal("the record is still there")
		}
	}
	if checked != row.AssetID {
		t.Fatalf("after-use check ran for %v, want %v", checked, row.AssetID)
	}

	busy := seedJob(t, db, StatusUploading, time.Now().Truncate(time.Second))
	if code, _ := crudCall(h, busy.TenantID, http.MethodDelete, "/jobs/"+busy.ID.String(), ""); code != http.StatusConflict {
		t.Fatalf("delete mid-upload = %d, want 409", code)
	}
}
