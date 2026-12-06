package creative

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	authclient "github.com/Bengo-Hub/shared-auth-client"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/creativeversion"
	"github.com/bengobox/marketflow-api/internal/httpapi"
	"github.com/bengobox/marketflow-api/internal/modules/brandimages"
)

// Change this scene (owner, 2026-12-05). On the storyboard, and still after the video is made, the
// owner describes in words what one scene should show instead, or picks a picture or clip for it,
// sees the cost and confirms. marketflow-ai rewrites the scene's visual with the change (one short
// step, free). Then:
//   - on a storyboard waiting for review, only that scene's still is drawn again (every other still
//     is kept as it is) and the plan waits for the owner's approval as usual;
//   - on a finished video, a revision is made (ReviseVideoAd), its one scene is drawn again, and
//     once the still is ready the revision is approved for the owner and rendered: the scene cache
//     reuses every other scene, so only the changed scene's clip and voice are paid for.
// The cost shown first is the registry's prices through marketflow-ai (the storyboard price and
// the render quote), the same ones that are charged; the provider's USD is shown to the platform
// only. Changes are unlimited while the credits allow.

const (
	// metaChangeScene is the scene a change redraws; every other still is kept as it is.
	metaChangeScene = "change_scene"
	// metaChangeRender asks for the render once the changed still is ready (a finished video).
	metaChangeRender = "change_render"
	// metaSceneChanges is the history of a version's scene changes.
	metaSceneChanges = "scene_changes"
	// maxSceneChangeChars bounds the owner's words.
	maxSceneChangeChars = 400
	// maxChangedVisual bounds a visual sent back from the quote.
	maxChangedVisual = 400
)

// Stages a change applies at.
const (
	ChangeStageStoryboard = "storyboard"
	ChangeStageVideo      = "video"
)

// SceneChangeInput is the owner's change of one scene.
type SceneChangeInput struct {
	// Change is what the scene should show instead, in the owner's words.
	Change string `json:"change"`
	// AssetURL is a picture or clip from the picker the scene is made from (optional).
	AssetURL string `json:"asset_url"`
	// AssetKind is "clip" for a clip; anything else is a picture.
	AssetKind string `json:"asset_kind"`
	// Visual is the new visual the quote showed; sent back with confirm, so what is made is what
	// the owner saw. Empty rewrites it again.
	Visual string `json:"visual"`
	// Confirm makes the change; without it only the cost is answered.
	Confirm bool `json:"confirm"`
}

// SceneChangeResult is the cost of a change and, once confirmed, the version that changes.
type SceneChangeResult struct {
	Stage   string `json:"stage"`
	SceneID string `json:"scene_id"`
	Visual  string `json:"visual"`
	// Credits is what the change costs: the still, and for a finished video the render of the
	// changed scene (the other scenes are reused for free).
	Credits int  `json:"credits"`
	Balance int  `json:"balance"` // -1: unlimited or unknown
	Enough  bool `json:"enough"`
	// CostUSD is the provider cost, for the platform only.
	CostUSD *float64             `json:"cost_usd,omitempty"`
	Version *ent.CreativeVersion `json:"version,omitempty"`
	// Joined says the change goes into the video's pending revision with the earlier changes, and
	// they are made together.
	Joined bool `json:"joined,omitempty"`
}

// sceneChangeCall is marketflow-ai's POST /api/v1/internal/creative/script/scene-change body.
type sceneChangeCall struct {
	TenantID  string      `json:"tenant_id"`
	VersionID string      `json:"version_id"`
	Scene     ScriptScene `json:"scene"`
	Change    string      `json:"change"`
}

type sceneChangeReply struct {
	Visual            string  `json:"visual"`
	StoryboardCredits int     `json:"storyboard_credits"`
	StillUSD          float64 `json:"still_usd"`
}

// changeVisual asks marketflow-ai for the scene's new visual and the price of one new still.
func (r *Renderer) changeVisual(ctx context.Context, v *ent.CreativeVersion, sc ScriptScene, change string) (sceneChangeReply, error) {
	var out sceneChangeReply
	data, status, err := r.aiCall(ctx, http.MethodPost, "/api/v1/internal/creative/script/scene-change",
		sceneChangeCall{TenantID: v.TenantID.String(), VersionID: v.ID.String(), Scene: sc, Change: change}, 60*time.Second)
	if err != nil {
		return out, err
	}
	if status != http.StatusOK {
		return out, aiStatusError(status, data)
	}
	if json.Unmarshal(data, &out) != nil {
		return out, errors.New("marketflow-ai sent an unreadable scene change")
	}
	return out, nil
}

// changeStage is where a version's scenes can be changed now.
func changeStage(v *ent.CreativeVersion) (string, error) {
	if v.Kind != KindVideoAd {
		return "", fmt.Errorf("%w: only a video ad has scenes to change", ErrConflict)
	}
	switch v.Status {
	case StatusReady, StatusApproved:
		return ChangeStageVideo, nil
	case StatusScriptReady:
		if sb, ok := v.Metadata["storyboard"].(map[string]any); ok && sb["stills"] != nil {
			return ChangeStageStoryboard, nil
		}
		return "", fmt.Errorf("%w: make the storyboard first, or edit the scene in the script", ErrConflict)
	}
	return "", fmt.Errorf("%w: this video ad is being made; change a scene once it is ready", ErrConflict)
}

// scriptOf reads a version's script.
func scriptOf(v *ent.CreativeVersion) (VideoScript, error) {
	var script VideoScript
	if b, err := json.Marshal(v.Copy["script"]); err != nil || json.Unmarshal(b, &script) != nil || len(script.Scenes) == 0 {
		return script, fmt.Errorf("%w: this video ad has no script", ErrConflict)
	}
	return script, nil
}

// stillScene reports whether a scene's change draws a new still (a made-up scene); a scene shown
// from the owner's clip or photo as it is costs no still.
func stillScene(sc ScriptScene) bool {
	return sc.Shot == "b_roll" || sc.Shot == "product_scene" || sc.Shot == "end_card"
}

// applyChangeAsset makes the scene from the picked picture or clip: a clip is shown as the
// owner's footage; a public picture becomes a real scene in the setting (product_scene, the
// owner_scenes step); the tenant's own brand picture is kept by key; a shared payment picture is
// used by the paying scene step on its own. It changes the script scene and the version metadata.
func applyChangeAsset(meta map[string]any, script *VideoScript, i int, tenantID uuid.UUID, in SceneChangeInput, shared ResourcePool) error {
	u := strings.TrimSpace(in.AssetURL)
	if u == "" {
		return nil
	}
	if !httpURL(u) {
		return invalid("asset_url must be an http(s) link")
	}
	sc := &script.Scenes[i]
	for _, it := range shared.Items {
		if f, ok := shared.Files[it.ID]; ok && sameLink(f.URL) == sameLink(u) && it.uses(PoolUsePayRef) {
			// The paying scene step draws it into the business's setting (frames.go withPayRefs).
			sc.Shot = "b_roll"
			if !saysAny(sc.Visual+" "+sc.Voiceover, it.Match) {
				sc.Visual = strings.TrimRight(strings.TrimSpace(sc.Visual), ". ") + ". The customer pays with mobile money on their phone"
			}
			return nil
		}
	}
	photos := strs(meta["photo_urls"])
	keys := strs(meta[metaBrandImageKeys])
	if strings.EqualFold(in.AssetKind, "clip") {
		footage := strs(meta["footage_urls"])
		idx := slices.Index(footage, u)
		if idx < 0 {
			if len(footage) >= maxAdFootage {
				return invalid(fmt.Sprintf("a video ad uses up to %d clips", maxAdFootage))
			}
			footage = append(footage, u)
			idx = len(footage) - 1
			meta["footage_urls"] = footage
		}
		sc.Shot, sc.Asset, sc.StartS = "owner_footage", idx+1, 0
		return nil
	}
	if k := brandimages.KeyInLink(u, tenantID); k != "" {
		idx := slices.Index(keys, k)
		if idx < 0 {
			if len(photos)+len(keys) >= maxAdPhotos {
				return invalid(fmt.Sprintf("a video ad uses up to %d pictures", maxAdPhotos))
			}
			keys = append(keys, k)
			idx = len(keys) - 1
			meta[metaBrandImageKeys] = keys
		}
		sc.Asset = len(photos) + idx + 1
		return nil
	}
	idx := slices.Index(photos, u)
	if idx < 0 {
		if len(photos)+len(keys) >= maxAdPhotos {
			return invalid(fmt.Sprintf("a video ad uses up to %d pictures", maxAdPhotos))
		}
		old := len(photos)
		photos = append(photos, u)
		idx = len(photos) - 1
		meta["photo_urls"] = photos
		// The brand pictures come after the offering's photos: their numbers move up by one.
		for k := range script.Scenes {
			if s := &script.Scenes[k]; s.Shot != "owner_footage" && s.Asset > old {
				s.Asset++
			}
		}
	}
	sc.Shot, sc.Asset = "product_scene", idx+1
	return nil
}

// sceneIndexOf is the index of the scene with the id, or -1.
func sceneIndexOf(script VideoScript, id string) int {
	return slices.IndexFunc(script.Scenes, func(s ScriptScene) bool { return s.ID == id })
}

// viewerSeesUSD is the showUSD rule: the provider's USD is for the platform owner and superusers.
func viewerSeesUSD(ctx context.Context) bool {
	c, ok := authclient.ClaimsFromContext(ctx)
	return ok && c != nil && (c.IsPlatformOwner || c.IsSuperuser())
}

// pendingChange is the revision a finished video's scene changes gather in: the newest revision of
// it that holds a scene change and is not made yet. The owner, 2026-12-05: on hadia's video two
// scenes were changed one after the other; the first went to a revision waiting for its approval,
// the second made another revision from the finished video, and only the second was rendered, so
// the first change was lost. Every change now joins the one pending revision and they render
// together. nil when there is none.
func (s *Service) pendingChange(ctx context.Context, tenantID uuid.UUID, finished *ent.CreativeVersion) (*ent.CreativeVersion, error) {
	if finished.Kind != KindVideoAd || (finished.Status != StatusReady && finished.Status != StatusApproved) {
		return nil, nil
	}
	list, err := s.db.CreativeVersion.Query().
		Where(creativeversion.TenantID(tenantID), creativeversion.ParentVersionID(finished.ID), creativeversion.KindEQ(KindVideoAd),
			creativeversion.StatusIn(StatusScriptReady, StatusQueued, StatusRendering)).
		Order(ent.Desc(creativeversion.FieldCreatedAt)).Limit(10).All(ctx)
	if err != nil {
		return nil, err
	}
	for _, p := range list {
		if changes, _ := p.Metadata[metaSceneChanges].([]any); len(changes) > 0 {
			return p, nil
		}
	}
	return nil, nil
}

// joinPending points a change on a finished video at its pending revision. A revision still being
// drawn or made cannot take another change safely: the owner is told to wait, never left with a
// change that silently goes nowhere.
func (h *Handler) joinPending(ctx context.Context, tenantID uuid.UUID, v *ent.CreativeVersion) (*ent.CreativeVersion, bool, error) {
	p, err := h.svc.pendingChange(ctx, tenantID, v)
	if err != nil || p == nil {
		return v, false, err
	}
	if p.Status != StatusScriptReady {
		return v, false, fmt.Errorf("%w: your last change to this video is still being made; change this scene once it is ready (nothing was charged)", ErrConflict)
	}
	if sb, ok := p.Metadata["storyboard"].(map[string]any); !ok || sb["stills"] == nil {
		return v, false, fmt.Errorf("%w: the new version of this video has no storyboard yet; make it first, then change this scene", ErrConflict)
	}
	return p, true, nil
}

// quoteChange works out the change's visual and cost on a copy of the version; nothing is saved.
// joined is a change on a finished video gathered in its pending revision v: priced and made as a
// finished video's change (its render included), on v itself.
func (h *Handler) quoteChange(ctx context.Context, v *ent.CreativeVersion, sceneID string, in SceneChangeInput, joined bool) (SceneChangeResult, VideoScript, map[string]any, error) {
	res := SceneChangeResult{SceneID: sceneID, Balance: -1}
	stage, err := changeStage(v)
	if err != nil {
		return res, VideoScript{}, nil, err
	}
	if joined {
		stage = ChangeStageVideo
	}
	res.Stage, res.Joined = stage, joined
	script, err := scriptOf(v)
	if err != nil {
		return res, script, nil, err
	}
	i := sceneIndexOf(script, sceneID)
	if i < 0 {
		return res, script, nil, fmt.Errorf("%w: no such scene", ErrNotFoundScene)
	}
	if script.Scenes[i].Shot == "presenter" {
		return res, script, nil, invalid("a presenter scene changes with Redraw presenter or by editing its words")
	}
	in.Change = strings.Join(strings.Fields(in.Change), " ")
	if utf8.RuneCountInString(in.Change) > maxSceneChangeChars {
		return res, script, nil, invalid(fmt.Sprintf("describe the change in up to %d characters", maxSceneChangeChars))
	}
	if in.Change == "" && strings.TrimSpace(in.AssetURL) == "" {
		return res, script, nil, invalid("describe the change or pick a picture or clip")
	}
	meta := copyMap(v.Metadata)
	if err := applyChangeAsset(meta, &script, i, v.TenantID, in, SharedPool(ctx, h.svc.db)); err != nil {
		return res, script, nil, err
	}
	reply, err := h.jobs.changeVisual(ctx, v, script.Scenes[i], in.Change)
	if err != nil {
		return res, script, nil, err
	}
	visual := strings.Join(strings.Fields(in.Visual), " ")
	if visual == "" || utf8.RuneCountInString(visual) > maxChangedVisual {
		visual = reply.Visual
	}
	if visual != "" {
		script.Scenes[i].Visual = visual
	}
	res.Visual = script.Scenes[i].Visual
	usd := 0.0
	if stillScene(script.Scenes[i]) {
		res.Credits, usd = reply.StoryboardCredits, reply.StillUSD
	}
	// The render of a finished video: the quote of the version with the changed scene, the scene
	// cache counted, so the other scenes are free.
	if stage == ChangeStageVideo {
		probe := *v
		probe.Copy = copyMap(v.Copy)
		probe.Copy["script"] = toMap(script)
		probe.Metadata = meta
		q, err := h.jobs.renderQuote(ctx, &probe)
		if err != nil {
			return res, script, nil, err
		}
		res.Credits += q.CreditsNeeded
		res.Balance = q.Balance
		usd += q.Plan.CostUSD
	} else if h.svc.creditBalance != nil {
		if n, known := h.svc.creditBalance(ctx, v.TenantID); known {
			res.Balance = n
		}
	}
	res.Enough = res.Balance < 0 || res.Balance >= res.Credits
	if viewerSeesUSD(ctx) {
		res.CostUSD = &usd
	}
	return res, script, meta, nil
}

// ErrNotFoundScene is a scene id the script does not have.
var ErrNotFoundScene = errors.New("scene not found")

// renderQuoteReply is the part of marketflow-ai's render quote a change reads.
type renderQuoteReply struct {
	CreditsNeeded int `json:"credits_needed"`
	Balance       int `json:"balance"`
	Plan          struct {
		CostUSD float64 `json:"cost_usd"`
	} `json:"plan"`
}

// renderQuote reads the render quote of a version as it is in memory.
func (r *Renderer) renderQuote(ctx context.Context, v *ent.CreativeVersion) (renderQuoteReply, error) {
	var q renderQuoteReply
	data, status, err := r.QuoteVideoAd(ctx, v)
	if err != nil {
		return q, err
	}
	if status != http.StatusOK {
		return q, aiStatusError(status, data)
	}
	if json.Unmarshal(data, &q) != nil {
		return q, errors.New("marketflow-ai sent an unreadable quote")
	}
	return q, nil
}

// makeChange applies a quoted change: on a finished video to a new revision, else to the version.
func (h *Handler) makeChange(ctx context.Context, tenantID uuid.UUID, v *ent.CreativeVersion, res SceneChangeResult, script VideoScript,
	meta map[string]any, in SceneChangeInput, by *uuid.UUID) (*ent.CreativeVersion, error) {
	if !res.Enough {
		return nil, ErrCreditsExhausted
	}
	if err := h.svc.checkCredits(ctx, tenantID); err != nil {
		return nil, err
	}
	target := v
	if res.Joined {
		// The pending revision already holds the earlier changes: this one joins them, and the
		// revision is rendered once the new still is drawn.
		if _, ok := meta[metaChangeRender]; !ok {
			who := ""
			if by != nil {
				who = by.String()
			}
			meta[metaChangeRender] = map[string]any{"by": who, "from": str(v.Metadata["revision_of"])}
		}
	} else if res.Stage == ChangeStageVideo {
		rev, err := h.svc.ReviseVideoAd(ctx, tenantID, v.ID)
		if err != nil {
			return nil, err
		}
		target = rev
		// The revision copied the source's metadata; the change's lists go on it.
		next := copyMap(rev.Metadata)
		for _, k := range []string{"photo_urls", "footage_urls", metaBrandImageKeys} {
			if val, ok := meta[k]; ok {
				next[k] = val
			}
		}
		meta = next
		who := ""
		if by != nil {
			who = by.String()
		}
		meta[metaChangeRender] = map[string]any{"by": who, "from": v.ID.String()}
	}
	meta[metaChangeScene] = res.SceneID
	history, _ := meta[metaSceneChanges].([]any)
	entry := map[string]any{"scene_id": res.SceneID, "change": excerpt(strings.TrimSpace(in.Change), maxSceneChangeChars),
		"asset_url": strings.TrimSpace(in.AssetURL), "stage": res.Stage, "credits": res.Credits, "at": h.svc.nowFn().UTC().Format(time.RFC3339)}
	if by != nil {
		entry["by"] = by.String()
	}
	meta[metaSceneChanges] = append(slices.Clone(history), entry)
	n, err := h.svc.db.CreativeVersion.Update().
		Where(creativeversion.ID(target.ID), creativeversion.TenantID(tenantID), creativeversion.StatusEQ(StatusScriptReady),
			creativeversion.UpdatedAtEQ(target.UpdatedAt)).
		SetMetadata(meta).Save(ctx)
	if err != nil {
		return nil, err
	}
	if n == 0 {
		return nil, fmt.Errorf("%w: the video changed meanwhile; try again", ErrConflict)
	}
	if _, err := h.svc.UpdateScript(ctx, tenantID, target.ID, ScriptInput{Script: &script}); err != nil {
		return nil, err
	}
	return h.svc.MakeStoryboardWith(ctx, tenantID, target.ID, StoryboardOptions{KeepUnchanged: true})
}

// ChangeScene handles POST /api/v1/creative/versions/{id}/scenes/{scene}/change.
// @Summary Change one scene of a video ad (storyboard or finished video)
// @Description Without confirm, answers the new visual and the cost (AI credits; the provider USD for the platform only). With confirm, redraws the scene's still and, for a finished video, remakes its clip in a revision that reuses every other scene. joined is true when the change went into the video's pending revision together with earlier scene changes, so one revision is made for all of them.
// @Tags Creative
// @Accept json
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param id path string true "Video ad version UUID"
// @Param scene path string true "Scene id"
// @Param body body SceneChangeInput true "The change"
// @Success 200 {object} SceneChangeResult
// @Failure 402 {object} httpapi.ErrorResponse
// @Failure 409 {object} httpapi.ErrorResponse
// @Security bearerAuth
// @Router /creative/versions/{id}/scenes/{scene}/change [post]
func (h *Handler) ChangeScene(w http.ResponseWriter, r *http.Request) {
	tid, ok := tenantOf(w, r)
	if !ok {
		return
	}
	id, ok := idParam(w, r)
	if !ok {
		return
	}
	if h.jobs == nil {
		httpapi.Error(w, http.StatusServiceUnavailable, "unavailable", "video is not available right now", nil)
		return
	}
	var in SceneChangeInput
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&in); err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_request", "invalid request body", nil)
		return
	}
	v, err := h.svc.version(r.Context(), tid, id)
	if err != nil {
		h.fail(w, err)
		return
	}
	if in.Confirm && v.Status != StatusScriptReady && !h.requireBrandImages(w, r, tid) {
		return
	}
	v, joined, err := h.joinPending(r.Context(), tid, v)
	if err != nil {
		h.changeFail(w, id, err)
		return
	}
	res, script, meta, err := h.quoteChange(r.Context(), v, chi.URLParam(r, "scene"), in, joined)
	if err != nil {
		h.changeFail(w, id, err)
		return
	}
	if !in.Confirm {
		w.Header().Set("Cache-Control", "no-store")
		httpapi.JSON(w, http.StatusOK, res)
		return
	}
	in.Visual = res.Visual
	nv, err := h.makeChange(r.Context(), tid, v, res, script, meta, in, userOf(r))
	if err != nil {
		h.changeFail(w, id, err)
		return
	}
	res.Version = nv
	httpapi.JSON(w, http.StatusOK, res)
}

func (h *Handler) changeFail(w http.ResponseWriter, id uuid.UUID, err error) {
	switch {
	case errors.Is(err, ErrNotFoundScene):
		httpapi.Error(w, http.StatusNotFound, "scene_not_found", "this video ad has no such scene", nil)
	case errors.Is(err, ErrConflict), errors.Is(err, ErrInvalid), errors.Is(err, ErrCreditsExhausted), errors.Is(err, ErrNotInPlan),
		errors.Is(err, ErrDraftLimit), errors.Is(err, ErrDailyCap), ent.IsNotFound(err):
		h.fail(w, err)
	default:
		h.logger.Warn("scene change failed", zap.String("version_id", id.String()), zap.Error(err))
		httpapi.Error(w, http.StatusServiceUnavailable, "change_unavailable", "the scene could not be changed right now; nothing was charged", nil)
	}
}

// renderChangedScene approves a finished video's revision once its changed still is ready, for the
// owner who confirmed the change and its cost, and renders it. A failure leaves the revision
// waiting for the owner's approval, as any storyboard does.
func (s *Service) renderChangedScene(ctx context.Context, tenantID, id uuid.UUID, by string) {
	v, err := s.version(ctx, tenantID, id)
	if err != nil {
		return
	}
	var who *uuid.UUID
	if u, err := uuid.Parse(by); err == nil {
		who = &u
	}
	if _, err := s.ApproveStoryboardAndPlan(ctx, tenantID, id, who, PlanFingerprint(v), nil); err != nil {
		s.logger.Warn("changed scene not approved for the render", zap.String("version_id", id.String()), zap.Error(err))
		return
	}
	if _, err := s.RenderVideoAd(ctx, tenantID, id); err != nil {
		s.logger.Warn("changed scene not rendered", zap.String("version_id", id.String()), zap.Error(err))
	}
}
