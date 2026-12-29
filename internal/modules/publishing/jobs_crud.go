package publishing

import (
	"encoding/json"
	"net/http"
	"strings"

	"entgo.io/ent/dialect/sql"
	"github.com/Bengo-Hub/pagination"
	"github.com/bengobox/marketflow-api/internal/httpapi"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/predicate"
	"github.com/bengobox/marketflow-api/internal/ent/publishjob"
)

// maxCaption is the longest caption any supported platform takes (YouTube descriptions, 5000).
const maxCaption = 5000

// jobFilters reads the calendar table's filters: status (one or a comma list), platform,
// account_id and q (words in the caption). Unknown values simply match nothing.
func jobFilters(q map[string][]string) ([]predicate.PublishJob, error) {
	get := func(k string) string {
		if v := q[k]; len(v) > 0 {
			return strings.TrimSpace(v[0])
		}
		return ""
	}
	var where []predicate.PublishJob
	if s := get("status"); s != "" {
		where = append(where, publishjob.StatusIn(splitList(s)...))
	}
	if p := get("platform"); p != "" {
		where = append(where, publishjob.PlatformIn(splitList(p)...))
	}
	if a := get("account_id"); a != "" {
		id, err := uuid.Parse(a)
		if err != nil {
			return nil, err
		}
		where = append(where, publishjob.ConnectedAccountIDEQ(id))
	}
	if text := get("q"); text != "" {
		where = append(where, publishjob.CaptionContainsFold(text))
	}
	return where, nil
}

func splitList(s string) []string {
	parts := strings.Split(s, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// listPage is GET /publishing/jobs with page (the shared offset pagination): the calendar
// table with a total, filters and order=desc for the past window.
func (h *Handler) listPage(w http.ResponseWriter, r *http.Request, tid uuid.UUID, base []predicate.PublishJob) {
	where, err := jobFilters(r.URL.Query())
	if err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_request", "account_id must be a UUID", nil)
		return
	}
	p := pagination.Parse(r)
	query := h.Store.DB.PublishJob.Query().Where(append(base, where...)...)
	// Counts per status for the window and every filter but status, for the summary chips.
	var byStatus []struct {
		Status string `json:"status"`
		Count  int    `json:"count"`
	}
	countWhere, _ := jobFilters(withoutStatus(r.URL.Query()))
	if err := h.Store.DB.PublishJob.Query().Where(append(base, countWhere...)...).
		GroupBy(publishjob.FieldStatus).Aggregate(ent.Count()).Scan(r.Context(), &byStatus); err != nil {
		h.fail(w, err)
		return
	}
	counts := make(map[string]int, len(byStatus))
	for _, s := range byStatus {
		counts[s.Status] = s.Count
	}
	total, err := query.Clone().Count(r.Context())
	if err != nil {
		h.fail(w, err)
		return
	}
	order := []publishjob.OrderOption{publishjob.ByScheduledAt(), publishjob.ByID()}
	if r.URL.Query().Get("order") == "desc" {
		order = []publishjob.OrderOption{publishjob.ByScheduledAt(sql.OrderDesc()), publishjob.ByID(sql.OrderDesc())}
	}
	rows, err := query.Order(order...).Offset(p.Offset).Limit(p.Limit).All(r.Context())
	if err != nil {
		h.fail(w, err)
		return
	}
	httpapi.JSON(w, http.StatusOK, JobTablePage{Response: pagination.NewResponse(h.Store.Views(r.Context(), tid, rows), total, p), Counts: counts})
}

// UpdateInput is the body of PATCH /publishing/jobs/{id}.
type UpdateInput struct {
	Caption *string `json:"caption"`
	// OverrideReason is why the caption is right as it is, after a compliance_review answer that
	// says may_override.
	OverrideReason string `json:"override_reason,omitempty"`
}

// Update handles PATCH /api/v1/publishing/jobs/{id}: a post that has not started yet gets a new
// caption. The time moves with POST /move, which knows the best-time windows.
// @Summary Edit a scheduled post
// @Tags Publishing
// @Accept json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param id path string true "Job UUID"
// @Success 200 {object} map[string]interface{}
// @Failure 409 {object} httpapi.ErrorResponse
// @Security bearerAuth
// @Router /publishing/jobs/{id} [patch]
func (h *Handler) Update(w http.ResponseWriter, r *http.Request) {
	var in UpdateInput
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&in); err != nil || in.Caption == nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_request", "caption is required", nil)
		return
	}
	caption := strings.TrimSpace(*in.Caption)
	if len([]rune(caption)) > maxCaption {
		httpapi.Error(w, http.StatusBadRequest, "invalid_request", "the caption is too long (5000 characters at most)", nil)
		return
	}
	if !h.newCaptionPasses(w, r, caption, in.OverrideReason) {
		return
	}
	h.transition(w, r, []string{StatusPending}, func(u *ent.PublishJobUpdate) *ent.PublishJobUpdate {
		return u.SetCaption(caption)
	}, "only a post that has not started can be edited")
}

// newCaptionPasses passes a scheduled post's changed caption through the compliance gate; false
// means the answer is written. A post that is gone or has started is left to transition's answer.
func (h *Handler) newCaptionPasses(w http.ResponseWriter, r *http.Request, caption, reason string) bool {
	if h.CheckCaption == nil {
		return true
	}
	tid, ok := tenantOf(w, r)
	if !ok || !h.allowed(w, r, tid) {
		return false
	}
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		return true
	}
	row, err := h.Store.DB.PublishJob.Query().
		Where(publishjob.IDEQ(id), publishjob.TenantIDEQ(tid), publishjob.StatusEQ(StatusPending)).Only(r.Context())
	if ent.IsNotFound(err) || err == nil && row.Caption == caption {
		return true
	}
	if err != nil {
		h.fail(w, err)
		return false
	}
	var version uuid.UUID // none when the file's row is gone: the words are read without its facts
	asset, err := h.Store.DB.CreativeAsset.Get(r.Context(), row.AssetID)
	if err == nil {
		version = asset.VersionID
	} else if !ent.IsNotFound(err) {
		h.fail(w, err)
		return false
	}
	return h.captionPasses(w, r, tid, version, caption, reason)
}

// deletable are the states whose record can be removed: anything not in the middle of an upload.
var deletable = []string{StatusPending, StatusFailed, StatusCancelled, StatusPublished, StatusDeletedOnPlatform}

// Delete handles DELETE /api/v1/publishing/jobs/{id}: the record is removed for good. A post
// that is on the platform stays there (Delete from platform removes it first); one mid-upload
// must finish or be cancelled before.
// @Summary Delete a post record
// @Tags Publishing
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param id path string true "Job UUID"
// @Success 204
// @Failure 409 {object} httpapi.ErrorResponse
// @Security bearerAuth
// @Router /publishing/jobs/{id} [delete]
func (h *Handler) Delete(w http.ResponseWriter, r *http.Request) {
	tid, ok := tenantOf(w, r)
	if !ok || !h.allowed(w, r, tid) {
		return
	}
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_id", "invalid id", nil)
		return
	}
	row, err := h.Store.DB.PublishJob.Query().Where(publishjob.IDEQ(id), publishjob.TenantIDEQ(tid)).Only(r.Context())
	if ent.IsNotFound(err) {
		httpapi.Error(w, http.StatusNotFound, "not_found", "not found", nil)
		return
	} else if err != nil {
		h.fail(w, err)
		return
	}
	// One conditional DELETE, so the worker cannot pick the job up between the check and here.
	n, err := h.Store.DB.PublishJob.Delete().
		Where(publishjob.IDEQ(id), publishjob.TenantIDEQ(tid), publishjob.StatusIn(deletable...)).
		Exec(r.Context())
	if err != nil {
		h.fail(w, err)
		return
	}
	if n == 0 {
		httpapi.Error(w, http.StatusConflict, "conflict", "this post is uploading now; cancel it or wait for it to finish", nil)
		return
	}
	h.Logger.Info("publish job deleted", zap.String("job_id", id.String()), zap.String("status", row.Status), zap.Time("scheduled_at", row.ScheduledAt))
	// The video may now be fully used (its other posts done), so its media lifecycle runs. The
	// job row is gone, so the check goes by its video.
	if h.OnAssetCheck != nil {
		if err := h.OnAssetCheck(r.Context(), row.AssetID); err != nil {
			h.Logger.Warn("after-use check failed", zap.String("asset", row.AssetID.String()), zap.Error(err))
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

// JobTablePage is one numbered page of the calendar table plus the number of posts in each
// status (the window and every filter but status), for the summary chips.
type JobTablePage struct {
	pagination.Response[JobView]
	Counts map[string]int `json:"counts"`
}

func withoutStatus(q map[string][]string) map[string][]string {
	out := make(map[string][]string, len(q))
	for k, v := range q {
		if k != "status" {
			out[k] = v
		}
	}
	return out
}
