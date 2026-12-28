package creative

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"entgo.io/ent/dialect/sql"
	"entgo.io/ent/dialect/sql/sqljson"
	sharedcache "github.com/Bengo-Hub/cache"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/creativeasset"
	"github.com/bengobox/marketflow-api/internal/ent/creativeversion"
	"github.com/bengobox/marketflow-api/internal/httpapi"
	"github.com/bengobox/marketflow-api/internal/modules/brandimages"
	"github.com/bengobox/marketflow-api/internal/platform/library"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
)

// Storage recycling for device uploads (owner, 2026-12-03): pictures and short clips uploaded
// from a phone or laptop to make an ad are generation inputs. While the tenant's uploads take
// less than the recycle level (InputRecycleKey threshold_pct of the plan's max_library_mb,
// default half) they are kept for reuse. Over it, the uploads a finished ad has used are hard
// deleted (the stored file and its row or Brand images entry), oldest use first, until the
// uploads are back under the level, so there is always room for new uploads. Never deleted:
//   - an input a version still needs: queued, rendering, script or storyboard waiting, ready
//     for review, or failed within retry_days (it can still be tried again);
//   - a posted asset (an uploaded clip that was approved or posted itself is not an input);
//   - an upload the owner marked Keep;
//   - logos, screenshots and pictures from the website, Google, AI or a linked picture;
//   - anything on a plan without a space limit (-1), or with recycling off.
// Recycling runs when an ad finishes, when a version is approved or discarded, and before a new
// clip upload.

// InputRecycleKey is the svcconfig object, platform row with a tenant's fields over it:
// {"threshold_pct": 50, "retry_days": 7, "off": false}.
const InputRecycleKey = "creative.input_recycle"

// Metadata of an uploaded clip's version.
const (
	metaInputUsedAt = "input_used_at"
	metaInputKeep   = "keep"
)

type recycleRules struct {
	Pct       int
	RetryDays int
	Off       bool
}

var defaultRecycleRules = recycleRules{Pct: 50, RetryDays: 7}

func recycleRulesFrom(obj map[string]any) recycleRules {
	r := defaultRecycleRules
	r.Pct = intIn(obj["threshold_pct"], 5, 100, r.Pct)
	r.RetryDays = intIn(obj["retry_days"], 0, 90, r.RetryDays)
	if b, ok := obj["off"].(bool); ok {
		r.Off = b
	}
	return r
}

// InputPictures is what recycling needs from the Brand images service.
type InputPictures interface {
	MarkUsed(ctx context.Context, tenantID uuid.UUID, keys []string) (int, error)
	Delete(ctx context.Context, tenantID uuid.UUID, id string) error
	SetKeep(ctx context.Context, tenantID uuid.UUID, id string, keep bool) (brandimages.View, error)
}

// objectDeleter removes a stored file (nil: clips are not recycled).
type objectDeleter = FileDeleter

// InputRecycler marks used inputs and recycles them.
type InputRecycler struct {
	db       *ent.Client
	guard    *library.Guard
	pictures InputPictures
	files    objectDeleter
	logger   *zap.Logger
	nowFn    func() time.Time
}

// NewInputRecycler builds the recycler; pictures or files nil leaves those inputs alone.
func NewInputRecycler(db *ent.Client, guard *library.Guard, pictures InputPictures, files objectDeleter, logger *zap.Logger) *InputRecycler {
	if logger == nil {
		logger = zap.NewNop()
	}
	return &InputRecycler{db: db, guard: guard, pictures: pictures, files: files, logger: logger.Named("creative.inputs"), nowFn: time.Now}
}

// Input kinds.
const (
	InputPicture = "picture"
	InputClip    = "clip"
)

// InputItem is one device upload as the owner sees it.
type InputItem struct {
	Kind   string     `json:"kind"` // picture or clip
	ID     string     `json:"id"`   // the brand image id, or the clip's version id
	Name   string     `json:"name,omitempty"`
	Bytes  int64      `json:"bytes"`
	UsedAt *time.Time `json:"used_at,omitempty"`
	Keep   bool       `json:"keep"`
	// InUse is true while a version still needs it (it is never recycled then).
	InUse bool `json:"in_use"`
	key   string
	url   string
	asset uuid.UUID
}

// InputSpace is the tenant's device uploads against the plan, and the rule, for the picker.
type InputSpace struct {
	UsedMB       int64       `json:"used_mb"`
	LimitMB      int64       `json:"limit_mb"` // -1: no limit
	RecycleAtMB  int64       `json:"recycle_at_mb"`
	ThresholdPct int         `json:"threshold_pct"`
	Recycles     bool        `json:"recycles"`
	Rule         string      `json:"rule"`
	Items        []InputItem `json:"items"`
	// Clip is the short clip upload limits (clip_upload.go), for the upload button.
	Clip ClipRules `json:"clip"`
}

// inventory lists the tenant's device uploads: Brand images uploaded from a device, and short
// clips uploaded for a scene or a remix that are ready (not posted).
func (r *InputRecycler) inventory(ctx context.Context, tenantID uuid.UUID) ([]InputItem, error) {
	var out []InputItem
	t, err := r.db.Tenant.Get(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	for _, img := range brandimages.Read(t.Metadata) {
		if !brandimages.Owned(img.Key, tenantID) || !brandimages.DeviceUpload(img) {
			continue
		}
		it := InputItem{Kind: InputPicture, ID: img.ID, Name: img.Name, Bytes: int64(img.Bytes), Keep: img.Keep, key: img.Key}
		if at, err := time.Parse(time.RFC3339, img.UsedAt); err == nil {
			it.UsedAt = &at
		}
		out = append(out, it)
	}
	vs, err := r.db.CreativeVersion.Query().
		Where(creativeversion.TenantID(tenantID), creativeversion.KindEQ(KindVideo), creativeversion.StatusEQ(StatusReady),
			func(s *sql.Selector) {
				s.Where(sqljson.ValueEQ(creativeversion.FieldMetadata, SourceUpload, sqljson.Path("source")))
				s.Where(sqljson.ValueIn(creativeversion.FieldMetadata, []any{library.ClipUses[0], library.ClipUses[1]}, sqljson.Path("use")))
			}).
		WithBrief().
		WithAssets(func(aq *ent.CreativeAssetQuery) {
			aq.Where(creativeasset.KindEQ(AssetVideo), creativeasset.PurgedAtIsNil())
		}).All(ctx)
	if err != nil {
		return nil, err
	}
	for _, v := range vs {
		if len(v.Edges.Assets) == 0 {
			continue
		}
		a := v.Edges.Assets[0]
		it := InputItem{Kind: InputClip, ID: v.ID.String(), Bytes: a.Bytes, Keep: v.Metadata[metaInputKeep] == true,
			key: a.StorageKey, url: a.URL, asset: a.ID}
		if v.Edges.Brief != nil {
			it.Name = v.Edges.Brief.Title
		}
		if at, err := time.Parse(time.RFC3339, str(v.Metadata[metaInputUsedAt])); err == nil {
			it.UsedAt = &at
		}
		out = append(out, it)
	}
	return out, nil
}

// neededStatuses are the version statuses that still need their inputs.
var neededStatuses = []string{StatusUploading, StatusQueued, StatusRendering, StatusScriptReady, StatusReady}

// inputRefs are the inputs a version names: brand image keys and photo and clip links.
func inputRefs(meta map[string]any) []string {
	var out []string
	for _, k := range []string{metaBrandImageKeys, "photo_urls", "footage_urls"} {
		out = append(out, strs(meta[k])...)
	}
	return out
}

// mentions reports whether a reference names the item (its key, or its link without the query).
func mentions(ref string, it InputItem) bool {
	if ref == "" {
		return false
	}
	if it.key != "" && strings.Contains(ref, it.key) {
		return true
	}
	return it.url != "" && linkWithoutQuery(ref) == linkWithoutQuery(it.url)
}

// markNeeded sets InUse on items a version still needs.
func (r *InputRecycler) markNeeded(ctx context.Context, tenantID uuid.UUID, items []InputItem, retryDays int) error {
	if len(items) == 0 {
		return nil
	}
	failedSince := r.nowFn().Add(-time.Duration(retryDays) * 24 * time.Hour)
	vs, err := r.db.CreativeVersion.Query().
		Where(creativeversion.TenantID(tenantID), creativeversion.Or(
			creativeversion.StatusIn(neededStatuses...),
			creativeversion.And(creativeversion.StatusEQ(StatusFailed), creativeversion.UpdatedAtGT(failedSince)))).
		Select(creativeversion.FieldMetadata).All(ctx)
	if err != nil {
		return err
	}
	for _, v := range vs {
		for _, ref := range inputRefs(v.Metadata) {
			for i := range items {
				if !items[i].InUse && mentions(ref, items[i]) {
					items[i].InUse = true
				}
			}
		}
	}
	return nil
}

// MarkUsed records that a finished version used its device uploads (its brand image keys, and
// the uploaded clips and brand pictures its photo and clip links name), then recycles.
func (r *InputRecycler) MarkUsed(ctx context.Context, v *ent.CreativeVersion) {
	if r == nil || v == nil {
		return
	}
	refs := inputRefs(v.Metadata)
	if len(refs) == 0 {
		return
	}
	items, err := r.inventory(ctx, v.TenantID)
	if err != nil {
		r.logger.Warn("inputs not read", zap.Error(err))
		return
	}
	now := r.nowFn().UTC().Format(time.RFC3339)
	var keys []string
	for _, it := range items {
		used := false
		for _, ref := range refs {
			if mentions(ref, it) {
				used = true
				break
			}
		}
		if !used {
			continue
		}
		switch it.Kind {
		case InputPicture:
			keys = append(keys, it.key)
		case InputClip:
			id, _ := uuid.Parse(it.ID)
			cv, err := r.db.CreativeVersion.Get(ctx, id)
			if err != nil {
				continue
			}
			meta := copyMap(cv.Metadata)
			meta[metaInputUsedAt] = now
			_ = r.db.CreativeVersion.UpdateOneID(id).SetMetadata(meta).Exec(ctx)
		}
	}
	if len(keys) > 0 && r.pictures != nil {
		if _, err := r.pictures.MarkUsed(ctx, v.TenantID, keys); err != nil {
			r.logger.Warn("used pictures not marked", zap.Error(err))
		}
	}
	r.Recycle(ctx, v.TenantID)
}

// Recycle deletes used, unneeded, unkept uploads, oldest use first, while the uploads are over
// the recycle level. It returns how many were deleted.
func (r *InputRecycler) Recycle(ctx context.Context, tenantID uuid.UUID) int {
	if r == nil {
		return 0
	}
	space, items, rules, err := r.space(ctx, tenantID)
	if err != nil {
		r.logger.Warn("inputs not recycled", zap.String("tenant_id", tenantID.String()), zap.Error(err))
		return 0
	}
	if !space.Recycles {
		return 0
	}
	level := space.RecycleAtMB << 20
	var total int64
	for _, it := range items {
		total += it.Bytes
	}
	if total <= level {
		return 0
	}
	if err := r.markNeeded(ctx, tenantID, items, rules.RetryDays); err != nil {
		r.logger.Warn("inputs in use not read; nothing recycled", zap.Error(err))
		return 0
	}
	cands := recyclable(items)
	n := 0
	for _, it := range cands {
		if total <= level {
			break
		}
		if err := r.remove(ctx, tenantID, it); err != nil {
			r.logger.Warn("input not recycled", zap.String("kind", it.Kind), zap.String("id", it.ID), zap.Error(err))
			continue
		}
		total -= it.Bytes
		n++
		r.logger.Info("input recycled", zap.String("tenant_id", tenantID.String()), zap.String("kind", it.Kind),
			zap.String("id", it.ID), zap.Int64("bytes", it.Bytes))
	}
	return n
}

// recyclable are the items that may go, oldest use first: used, not kept, not needed.
func recyclable(items []InputItem) []InputItem {
	var out []InputItem
	for _, it := range items {
		if it.UsedAt != nil && !it.Keep && !it.InUse {
			out = append(out, it)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].UsedAt.Before(*out[j].UsedAt) })
	return out
}

// remove hard deletes one upload: a picture through Brand images (its file and entry), a clip's
// file and asset row (its upload version then lists no file and is no longer offered).
func (r *InputRecycler) remove(ctx context.Context, tenantID uuid.UUID, it InputItem) error {
	switch it.Kind {
	case InputPicture:
		if r.pictures == nil {
			return fmt.Errorf("pictures not wired")
		}
		return r.pictures.Delete(ctx, tenantID, it.ID)
	case InputClip:
		if r.files == nil {
			return fmt.Errorf("files not wired")
		}
		if err := r.files.Delete(ctx, it.key); err != nil {
			return err
		}
		if err := r.db.CreativeAsset.DeleteOneID(it.asset).Exec(ctx); err != nil {
			return err
		}
		id, _ := uuid.Parse(it.ID)
		if cv, err := r.db.CreativeVersion.Get(ctx, id); err == nil {
			meta := copyMap(cv.Metadata)
			meta["recycled_at"] = r.nowFn().UTC().Format(time.RFC3339)
			_ = r.db.CreativeVersion.UpdateOneID(id).SetMetadata(meta).Exec(ctx)
		}
	}
	return nil
}

// space reads the uploads, the plan's limit and the rule.
func (r *InputRecycler) space(ctx context.Context, tenantID uuid.UUID) (InputSpace, []InputItem, recycleRules, error) {
	rules := recycleRulesFrom(svcconfig.Object(ctx, r.db, tenantID, InputRecycleKey))
	items, err := r.inventory(ctx, tenantID)
	if err != nil {
		return InputSpace{}, nil, rules, err
	}
	s := InputSpace{LimitMB: -1, ThresholdPct: rules.Pct}
	if r.guard != nil {
		s.LimitMB = r.guard.LimitMB(ctx, tenantID)
	}
	var total int64
	for _, it := range items {
		total += it.Bytes
	}
	s.UsedMB = (total + (1<<20 - 1)) >> 20
	if s.LimitMB > 0 {
		s.RecycleAtMB = s.LimitMB * int64(rules.Pct) / 100
		s.Recycles = !rules.Off
	}
	s.Rule = recycleRule(s)
	return s, items, rules, nil
}

// recycleRule is the rule in the owner's words.
func recycleRule(s InputSpace) string {
	if !s.Recycles {
		return "Your uploads are kept until you delete them."
	}
	return fmt.Sprintf("Your uploads are kept for reuse while they take less than %d MB (%d%% of your plan's %d MB). "+
		"Past that, uploads already used in a finished ad are deleted, oldest first, so there is room for new ones. "+
		"Uploads you mark Keep, and anything still being made or waiting for your review, are never deleted.",
		s.RecycleAtMB, s.ThresholdPct, s.LimitMB)
}

// Space is the tenant's device uploads and the rule, with which ones are still in use.
func (r *InputRecycler) Space(ctx context.Context, tenantID uuid.UUID) (InputSpace, error) {
	s, items, rules, err := r.space(ctx, tenantID)
	if err != nil {
		return s, err
	}
	if err := r.markNeeded(ctx, tenantID, items, rules.RetryDays); err != nil {
		return s, err
	}
	s.Items = items
	if s.Items == nil {
		s.Items = []InputItem{}
	}
	return s, nil
}

// SetKeep marks an upload to keep, or lets it be recycled again.
func (r *InputRecycler) SetKeep(ctx context.Context, tenantID uuid.UUID, kind, id string, keep bool) error {
	switch kind {
	case InputPicture:
		if r.pictures == nil {
			return &ent.NotFoundError{}
		}
		if _, err := r.pictures.SetKeep(ctx, tenantID, id, keep); err != nil {
			return &ent.NotFoundError{}
		}
		return nil
	case InputClip:
		vid, err := uuid.Parse(id)
		if err != nil {
			return &ent.NotFoundError{}
		}
		v, err := r.db.CreativeVersion.Query().Where(creativeversion.ID(vid), creativeversion.TenantID(tenantID),
			func(s *sql.Selector) {
				s.Where(sqljson.ValueEQ(creativeversion.FieldMetadata, SourceUpload, sqljson.Path("source")))
			}).Only(ctx)
		if err != nil {
			return &ent.NotFoundError{}
		}
		meta := copyMap(v.Metadata)
		if keep {
			meta[metaInputKeep] = true
		} else {
			delete(meta, metaInputKeep)
		}
		return r.db.CreativeVersion.UpdateOneID(v.ID).SetMetadata(meta).Exec(ctx)
	}
	return fmt.Errorf("%w: kind must be picture or clip", ErrInvalid)
}

// recycleLater recycles a tenant's uploads in the background (after an approval or a discard).
func (r *InputRecycler) recycleLater(tenantID uuid.UUID) {
	if r == nil {
		return
	}
	go func() {
		defer sharedcache.Recover(r.logger, "recycle uploads", zap.String("tenant", tenantID.String()))
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		r.Recycle(ctx, tenantID)
	}()
}

// WithInputRecycler recycles device uploads after approvals, discards and before clip uploads.
func (s *Service) WithInputRecycler(r *InputRecycler) *Service {
	s.inputs = r
	return s
}

// WithInputRecycler marks a finished version's device uploads used and recycles.
func (r *Renderer) WithInputRecycler(ir *InputRecycler) *Renderer {
	r.inputs = ir
	return r
}

// InputSpace handles GET /api/v1/creative/inputs: the device uploads' space, the rule and the
// uploads with their Keep and in-use marks.
// @Summary Your uploads' space and when used uploads are deleted
// @Tags Creative
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Success 200 {object} InputSpace
// @Security bearerAuth
// @Router /creative/inputs [get]
func (h *Handler) InputSpace(w http.ResponseWriter, r *http.Request) {
	tid, ok := tenantOf(w, r)
	if !ok {
		return
	}
	rules := h.svc.clipRules(r.Context(), tid)
	if h.svc.inputs == nil {
		httpapi.JSON(w, http.StatusOK, InputSpace{LimitMB: -1, Rule: "Your uploads are kept until you delete them.", Items: []InputItem{}, Clip: rules})
		return
	}
	s, err := h.svc.inputs.Space(r.Context(), tid)
	if err != nil {
		h.fail(w, err)
		return
	}
	s.Clip = rules
	httpapi.JSON(w, http.StatusOK, s)
}

// KeepInput handles PUT /api/v1/creative/inputs/{kind}/{id}/keep {"keep": true}.
// @Summary Keep an upload whatever the space, or let it be deleted once used
// @Tags Creative
// @Accept json
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param kind path string true "picture or clip"
// @Param id path string true "Brand image id or clip version id"
// @Success 204
// @Failure 404 {object} httpapi.ErrorResponse
// @Security bearerAuth
// @Router /creative/inputs/{kind}/{id}/keep [put]
func (h *Handler) KeepInput(w http.ResponseWriter, r *http.Request) {
	tid, ok := tenantOf(w, r)
	if !ok {
		return
	}
	var in struct {
		Keep bool `json:"keep"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<10)).Decode(&in); err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_body", "invalid json", nil)
		return
	}
	if h.svc.inputs == nil {
		httpapi.Error(w, http.StatusNotFound, "not_found", "upload not found", nil)
		return
	}
	if err := h.svc.inputs.SetKeep(r.Context(), tid, chi.URLParam(r, "kind"), chi.URLParam(r, "id"), in.Keep); err != nil {
		h.fail(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// linkWithoutQuery is a link compared without its query (a signed link's signature changes).
func linkWithoutQuery(raw string) string {
	s := sameLink(raw)
	if i := strings.IndexByte(s, '?'); i >= 0 {
		s = s[:i]
	}
	return s
}
