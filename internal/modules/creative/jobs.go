package creative

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	sharedcache "github.com/Bengo-Hub/cache"
	"github.com/Bengo-Hub/httpware"
	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/creativeversion"
	"github.com/google/uuid"
	"go.uber.org/zap"
)

// Motion posters and video ads take minutes, so marketflow-ai runs them as
// media jobs: the renderer starts one and returns, and marketflow-ai pushes the
// outcome to POST /api/v1/internal/creative/jobs/{version_id}. Polling
// GET /internal/creative/jobs/{version_id} is only the fallback for a push that
// never arrived (owner rule 2026-10-24: push first, poll as the fallback).

const (
	// jobPollAfter is how long a job may go without news before the renderer
	// asks marketflow-ai for it (the push normally comes first).
	jobPollAfter = 2 * time.Minute
	// jobDeadline fails a job still unsettled this long after it first started.
	jobDeadline  = 45 * time.Minute
	jobPollBatch = 20
)

// Job is marketflow-ai's media job state: the start reply, the pushed body and
// the status poll all carry it.
type Job struct {
	// Kind is "render" (a motion poster or a video ad) or "storyboard".
	Kind   string `json:"kind,omitempty"`
	Status string `json:"status"` // running | done | failed
	Result *struct {
		URL          string  `json:"url"`
		Key          string  `json:"key"`
		Bytes        int64   `json:"bytes"`
		Seconds      float64 `json:"seconds"`
		Width        int     `json:"width"`
		Height       int     `json:"height"`
		SHA256       string  `json:"sha256"`
		Route        string  `json:"route"`
		CostUSD      float64 `json:"cost_usd"`
		Attempts     int     `json:"attempts"`
		CaptionLines int     `json:"caption_lines"`
		// Video ads: the voice used and the scenes, kept for the scene cache.
		Voice  string           `json:"voice"`
		Scenes []map[string]any `json:"scenes"`
		// Voices are a two-voice UGC ad's voices by speaker (male, female); TwoVoiceNote says
		// why an ad written for two voices was read by one.
		Voices       map[string]string `json:"voices"`
		TwoVoiceNote string            `json:"two_voice_note"`
		// Music is the generated music, kept so the ad's revisions can reuse it.
		Music map[string]any `json:"music"`
		// Review is marketflow-ai's self-review of the finished ad (media/review.go).
		Review     map[string]any `json:"review"`
		Storyboard *struct {
			Actor   *storyboardActor  `json:"actor"`
			Stills  []storyboardStill `json:"stills"`
			CostUSD float64           `json:"cost_usd"`
			// Review is marketflow-ai's self-review of the stills (media/review.go).
			Review map[string]any `json:"review"`
			// EndCardPreview is the end card as it will render (its still with the overlay).
			EndCardPreview *struct {
				SceneID string `json:"scene_id"`
				URL     string `json:"url"`
				Key     string `json:"key"`
			} `json:"end_card_preview"`
		} `json:"storyboard"`
	} `json:"result,omitempty"`
	CreditsCharged int    `json:"credits_charged"`
	Error          string `json:"error,omitempty"`
	// Attempt counts how often the job was started.
	Attempt int `json:"attempt,omitempty"`
	// Refunded is false on a failed job that was lost with its pod: its charge
	// stands, so it is started again under the same charge key.
	Refunded bool `json:"refunded"`
	// Steps are a render's real steps (marketflow-ai media/progress.go, J6), pushed while it runs
	// and with the settled job; kept on the version as render_steps for the Studio card.
	Steps []JobStep `json:"steps,omitempty"`
}

// JobStep is one render step: key, label, pending|running|done|failed|skipped, scene counts and
// the provider's message when it failed.
type JobStep struct {
	Key    string `json:"key"`
	Label  string `json:"label"`
	Status string `json:"status"`
	Done   int    `json:"done,omitempty"`
	Total  int    `json:"total,omitempty"`
	Error  string `json:"error,omitempty"`
}

// metaRenderSteps holds the render's steps on the version's metadata.
const metaRenderSteps = "render_steps"

// maxRenderSteps bounds what a push may store.
const maxRenderSteps = 12

// storyboardActor is a presenter ad's actor still.
type storyboardActor struct {
	URL    string `json:"url"`
	Key    string `json:"key,omitempty"`
	Prompt string `json:"prompt"`
	Seed   int64  `json:"seed"`
	Route  string `json:"route,omitempty"`
	// Gender is the actor's look ("male", "female" or ""); later scripts follow it.
	Gender string `json:"gender,omitempty"`
	// FaceID is the consented person the actor was drawn from ("" for a synthetic one; faces.go).
	FaceID string `json:"face_id,omitempty"`
	// Logo, PlainURL and PlainKey: the actor drawn with the real logo on a banner behind them, and
	// the still without it (marketflow-ai media/branding.go).
	Logo     map[string]any `json:"logo,omitempty"`
	PlainURL string         `json:"plain_url,omitempty"`
	PlainKey string         `json:"plain_key,omitempty"`
}

// storyboardStill is one scene's storyboard frame.
type storyboardStill struct {
	SceneID string  `json:"scene_id"`
	URL     string  `json:"url,omitempty"`
	Key     string  `json:"key,omitempty"`
	Source  string  `json:"source"`
	Route   string  `json:"route,omitempty"`
	CostUSD float64 `json:"cost_usd,omitempty"`
	// Prompt is the exact prompt a generated still was drawn from; Reused marks one kept from the
	// previous storyboard (settings_reset.go).
	Prompt string `json:"prompt,omitempty"`
	Reused bool   `json:"reused,omitempty"`
	// Logo is the real logo placed on a surface in the still; PlainURL and PlainKey are the still
	// without it, the clip's fallback (marketflow-ai media/branding.go).
	Logo     map[string]any `json:"logo,omitempty"`
	PlainURL string         `json:"plain_url,omitempty"`
	PlainKey string         `json:"plain_key,omitempty"`
	// Screen is the tenant's own screenshot placed on a device in the still (screens.go).
	Screen map[string]any `json:"screen,omitempty"`
	// Cue is the short writing the still carries (cues.go).
	Cue string `json:"cue,omitempty"`
}

// jobKinds are the version kinds made by media jobs.
var jobKinds = []string{KindVideo, KindVideoAd}

// errJobBusy is a 429: marketflow-ai is making as many videos as it may.
var errJobBusy = errors.New("marketflow-ai is busy with other videos")

// errJobLost is a 404 from the status poll: marketflow-ai has no job for it.
var errJobLost = errors.New("marketflow-ai has no job for this version")

// aiError is a 400 or 422 from marketflow-ai: its message tells the owner what
// to change, and nothing was charged.
type aiError struct{ msg string }

func (e *aiError) Error() string { return e.msg }

// startJob asks marketflow-ai to start a claimed version's media job (path is
// the start route, body its request). It returns at once; the job settles
// through the push (or the fallback poll).
func (r *Renderer) startJob(ctx context.Context, v *ent.CreativeVersion, meta map[string]any, path string, body any) {
	meta["attempts"] = intOf(meta["attempts"]) + 1
	delete(meta, metaRenderSteps) // a new start reports its own steps
	if _, ok := meta["job_started_at"]; !ok {
		meta["job_started_at"] = r.nowFn().UTC().Format(time.RFC3339)
	}
	_, _ = r.db.CreativeVersion.UpdateOneID(v.ID).SetMetadata(meta).Save(ctx)

	job, err := r.jobRequest(ctx, http.MethodPost, path, body)
	switch {
	case errors.Is(err, errJobBusy):
		// Not an attempt: back in the queue for the next tick.
		meta["attempts"] = intOf(meta["attempts"]) - 1
		_ = r.db.CreativeVersion.UpdateOneID(v.ID).SetStatus(StatusQueued).SetMetadata(meta).Exec(ctx)
	case err != nil && storyboardRefusal(v, err):
		// The storyboard's words or settings were refused with a reason for the owner (the words
		// check's copy_review, a bad setting): back to the script, editable, with the reason. A
		// failed version's Try again would only meet the same refusal (owner, 2026-12-03).
		var ae *aiError
		errors.As(err, &ae)
		r.failStoryboard(ctx, v.ID, ae.msg)
	case err != nil:
		r.failJob(ctx, v.ID, err)
	case job.Status != "running":
		// Already done (a restart after the video was made): settle it now.
		if err := r.SettleJob(ctx, v.ID, *job); err != nil {
			r.logger.Error("video made but not recorded", zap.String("version_id", v.ID.String()), zap.Error(err))
		}
	}
}

// pollJobs is the fallback for a lost push: it asks marketflow-ai about jobs
// that have had no news for jobPollAfter, and fails those past the deadline.
// A video ad still writing its script is not a job (recoverStale has it).
func (r *Renderer) pollJobs(ctx context.Context) {
	waiting, err := r.db.CreativeVersion.Query().
		Where(creativeversion.StatusEQ(StatusRendering), creativeversion.KindIn(jobKinds...),
			creativeversion.UpdatedAtLT(r.nowFn().Add(-jobPollAfter))).
		Limit(jobPollBatch).
		All(ctx)
	if err != nil {
		return
	}
	for _, v := range waiting {
		path := "/api/v1/internal/creative/jobs/" + v.ID.String()
		switch {
		case v.Kind == KindVideoAd && stage(v) == StageStoryboard:
			path += "?kind=storyboard"
		case v.Kind == KindVideoAd && stage(v) != StageRender:
			continue
		}
		job, err := r.jobRequest(ctx, http.MethodGet, path, nil)
		if err == nil && job.Status != "running" {
			// A running job's steps come by push; touchJob below keeps the deadline check.
			if err := r.SettleJob(ctx, v.ID, *job); err != nil {
				r.logger.Warn("job poll not recorded", zap.String("version_id", v.ID.String()), zap.Error(err))
			}
		}
		if err != nil || job.Status == "running" {
			r.touchJob(ctx, v, errors.Is(err, errJobLost))
		}
	}
}

// touchJob records a poll with no result so the next one waits jobPollAfter;
// a job past its deadline fails, and one marketflow-ai has no job for goes
// back in the queue.
func (r *Renderer) touchJob(ctx context.Context, v *ent.CreativeVersion, lost bool) {
	started, _ := time.Parse(time.RFC3339, str(v.Metadata["job_started_at"]))
	u := r.db.CreativeVersion.Update().
		Where(creativeversion.ID(v.ID), creativeversion.StatusEQ(StatusRendering), creativeversion.UpdatedAt(v.UpdatedAt))
	meta := copyMap(v.Metadata)
	switch {
	case !started.IsZero() && r.nowFn().Sub(started) > jobDeadline, lost && intOf(meta["attempts"]) >= maxAttempts:
		kind := "render"
		if v.Kind == KindVideoAd && stage(v) == StageStoryboard {
			kind = "storyboard"
		}
		r.refundLost(ctx, v, kind)
		if kind == "storyboard" {
			r.failStoryboard(ctx, v.ID, "the storyboard took too long; try again")
			return
		}
		u.SetStatus(StatusFailed).SetError("the video took too long; try again")
		if n, err := u.Save(ctx); err == nil && n > 0 {
			r.notifyRenderFailed(ctx, v.ID, "")
		}
		return
	case lost:
		u.SetStatus(StatusQueued)
	default:
		meta["polled_at"] = r.nowFn().UTC().Format(time.RFC3339)
		u.SetMetadata(meta)
	}
	_, _ = u.Save(ctx)
}

// SettleJob records a media job's outcome on its version, from the push or the
// poll. It is idempotent: only a version still rendering changes, so a late or
// repeated report does nothing.
func (r *Renderer) SettleJob(ctx context.Context, id uuid.UUID, job Job) error {
	v, err := r.db.CreativeVersion.Query().
		Where(creativeversion.ID(id), creativeversion.KindIn(jobKinds...)).
		Only(ctx)
	if err != nil {
		return err
	}
	if v.Status != StatusRendering {
		return nil
	}
	// A storyboard and a render report to the same version; each settles only its own stage.
	isBoard := v.Kind == KindVideoAd && stage(v) == StageStoryboard
	if job.Kind != "" && (job.Kind == "storyboard") != isBoard {
		return nil
	}
	if isBoard {
		return r.settleStoryboard(ctx, v, job)
	}
	pending := r.db.CreativeVersion.Update().
		Where(creativeversion.ID(id), creativeversion.StatusEQ(StatusRendering))
	if len(job.Steps) > maxRenderSteps {
		job.Steps = job.Steps[:maxRenderSteps]
	}
	if job.Status == "running" {
		// A progress push (J6): only the steps change; the version stays rendering. Writing it
		// also counts as news, so the fallback poll waits.
		if len(job.Steps) == 0 {
			return nil
		}
		meta := copyMap(v.Metadata)
		meta[metaRenderSteps] = job.Steps
		_, err := pending.Where(creativeversion.UpdatedAt(v.UpdatedAt)).SetMetadata(meta).Save(ctx)
		return err
	}
	switch {
	case job.Status == "done" && job.Result != nil && job.Result.URL != "" && job.Result.Key != "":
		res := job.Result
		meta := copyMap(v.Metadata)
		if len(job.Steps) > 0 {
			meta[metaRenderSteps] = job.Steps
		}
		meta["route"], meta["cost_usd"], meta["provider_attempts"] = res.Route, res.CostUSD, res.Attempts
		if res.CaptionLines > 0 {
			meta["caption_lines"] = res.CaptionLines
		}
		if len(res.Scenes) > 0 {
			cache := make([]any, 0, len(res.Scenes))
			for _, sc := range res.Scenes {
				cache = append(cache, sc)
			}
			meta["scene_cache"] = cache
		}
		if len(res.Review) > 0 {
			meta["review"] = res.Review
		}
		if res.Music != nil {
			// The generated music, kept so a revision with the same mood reuses it (WP1).
			meta["music_cache"] = res.Music
		}
		if res.Voice != "" {
			meta["voice_used"] = res.Voice
		}
		if len(res.Voices) > 0 {
			meta["voices_used"] = res.Voices
		}
		if res.TwoVoiceNote != "" {
			meta["two_voice_note"] = res.TwoVoiceNote
		}
		settled := false // this report moved the version, so its message goes once
		err := withTx(ctx, r.db, func(tx *ent.Tx) error {
			n, err := tx.CreativeVersion.Update().
				Where(creativeversion.ID(id), creativeversion.StatusEQ(StatusRendering)).
				SetStatus(StatusReady).SetCredits(v.Credits + job.CreditsCharged).SetMetadata(meta).ClearError().
				Save(ctx)
			if err != nil || n == 0 {
				return err
			}
			settled = true
			a := tx.CreativeAsset.Create().
				SetTenantID(v.TenantID).SetVersionID(id).SetKind(AssetVideo).
				SetStorageKey(res.Key).SetURL(res.URL).SetBytes(res.Bytes).
				SetWidth(res.Width).SetHeight(res.Height).SetDurationMs(int(res.Seconds * 1000)).
				SetExpiresAt(r.nowFn().Add(DraftTTL))
			if res.SHA256 != "" {
				a.SetSha256(res.SHA256)
			}
			if _, err = a.Save(ctx); err != nil {
				return err
			}
			// The scenes' voice-overs and clips are this version's files too (a reused
			// scene was copied under this version's name), so the purge removes them.
			for _, sc := range res.Scenes {
				for kind, key := range map[string]string{AssetAudio: str(sc["audio_key"]), AssetSceneClip: str(sc["video_key"])} {
					if key == "" {
						continue
					}
					url := str(sc["audio_url"])
					if kind == AssetSceneClip {
						url = str(sc["video_url"])
					}
					if err := r.recordAsset(ctx, tx, v, kind, key, url, map[string]any{"scene_id": str(sc["scene_id"])}); err != nil {
						return err
					}
				}
			}
			return nil
		})
		if err == nil && settled && r.inputs != nil {
			// The device uploads this version used are marked used; over the recycle level the
			// used ones no version still needs are deleted (input_recycle.go).
			go func(v *ent.CreativeVersion) {
				defer sharedcache.Recover(r.logger, "mark inputs used", zap.String("version", v.ID.String()))
				ictx, cancel := context.WithTimeout(context.Background(), time.Minute)
				defer cancel()
				r.inputs.MarkUsed(ictx, v)
			}(v)
		}
		if err == nil && settled && v.Kind == KindVideoAd {
			// A WhatsApp turn's video: the finished ad's link goes to the requester.
			r.notifyOSTurn(ctx, v, OSTurnRenderDone, []string{res.URL}, "")
			// An autopilot video in veto-window mode: its post is scheduled after the window.
			r.notifyAutopilot(ctx, v, AutopilotRenderDone)
		}
		return err
	case job.Status == "failed" && job.Refunded:
		msg := job.Error
		if msg == "" {
			msg = "the video could not be made right now; nothing was charged"
		}
		if len(job.Steps) > 0 {
			// The step that failed, with the provider's words, stays on the card next to Retry.
			meta := copyMap(v.Metadata)
			meta[metaRenderSteps] = job.Steps
			pending.SetMetadata(meta)
		}
		n, err := pending.SetStatus(StatusFailed).SetError(excerpt(msg, 480)).Save(ctx)
		if err == nil && n > 0 {
			r.notifyRenderFailed(ctx, id, msg)
		}
		return err
	case job.Status == "failed":
		// Lost with its pod and not refunded: start again under the same charge key.
		if intOf(v.Metadata["attempts"]) >= maxAttempts {
			r.refundLost(ctx, v, "render")
			n, err := pending.SetStatus(StatusFailed).SetError("the video took too long; try again").Save(ctx)
			if err == nil && n > 0 {
				r.notifyRenderFailed(ctx, id, "")
			}
			return err
		}
		_, err := pending.SetStatus(StatusQueued).Save(ctx)
		return err
	}
	return nil // still running
}

func (r *Renderer) jobRequest(ctx context.Context, method, path string, body any) (*Job, error) {
	data, status, err := r.aiCall(ctx, method, path, body, 30*time.Second)
	if err != nil {
		return nil, err
	}
	switch status {
	case http.StatusOK, http.StatusAccepted:
		var job Job
		if err := json.Unmarshal(data, &job); err != nil || job.Status == "" {
			return nil, fmt.Errorf("marketflow-ai sent an unreadable job reply")
		}
		return &job, nil
	case http.StatusTooManyRequests:
		return nil, errJobBusy
	case http.StatusNotFound:
		if method == http.MethodGet {
			return nil, errJobLost
		}
	}
	return nil, aiStatusError(status, data)
}

// aiCall sends one request to marketflow-ai with the service key and returns
// the body and status.
func (r *Renderer) aiCall(ctx context.Context, method, path string, body any, timeout time.Duration) ([]byte, int, error) {
	var rd io.Reader
	if body != nil {
		buf, _ := json.Marshal(body)
		rd = bytes.NewReader(buf)
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, r.aiBaseURL+path, rd)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(httpware.HeaderAPIKey, r.serviceKey)
	resp, err := r.hc.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	return data, resp.StatusCode, nil
}

// aiStatusError turns a failed marketflow-ai reply into an error: 402 is the
// credits error, 400 and 422 carry marketflow-ai's message for the owner.
func aiStatusError(status int, data []byte) error {
	var e struct {
		Error string `json:"error"`
	}
	_ = json.Unmarshal(data, &e)
	switch {
	case status == http.StatusPaymentRequired:
		return errNoCredits
	case (status == http.StatusBadRequest || status == http.StatusUnprocessableEntity) && e.Error != "":
		return &aiError{msg: e.Error}
	}
	if e.Error == "" {
		e.Error = http.StatusText(status)
	}
	return fmt.Errorf("marketflow-ai %d: %s", status, e.Error)
}

// failJob records why a job did not start. marketflow-ai charges only once a
// job has started, so nothing was charged.
func (r *Renderer) failJob(ctx context.Context, id uuid.UUID, err error) {
	msg := "the video could not be made right now; nothing was charged"
	var ae *aiError
	switch {
	case errors.Is(err, errNoCredits):
		msg = "not enough AI credits for this video"
	case errors.As(err, &ae):
		msg = excerpt(ae.msg, 480)
	}
	r.logger.Warn("video job did not start", zap.String("version_id", id.String()), zap.Error(err))
	n, err := r.db.CreativeVersion.Update().
		Where(creativeversion.ID(id), creativeversion.StatusEQ(StatusRendering)).
		SetStatus(StatusFailed).SetError(msg).Save(ctx)
	if err == nil && n > 0 {
		// A render that could not start (for example too few credits) is a terminal failure too.
		r.notifyRenderFailed(ctx, id, msg)
	}
}

// storyboardRefusal reports a video ad's storyboard start that marketflow-ai refused with a
// message for the owner (400 or 422), as opposed to an outage or a credits refusal.
func storyboardRefusal(v *ent.CreativeVersion, err error) bool {
	if v.Kind != KindVideoAd || stage(v) != StageStoryboard {
		return false
	}
	var ae *aiError
	return errors.As(err, &ae) && ae.msg != ""
}
