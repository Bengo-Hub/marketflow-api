package publishing

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"strings"
	"time"
)

// Job statuses (PublishJob.status).
const (
	StatusPending    = "pending"
	StatusUploading  = "uploading"
	StatusProcessing = "processing"
	StatusPublished  = "published"
	StatusFailed     = "failed"
	StatusCancelled  = "cancelled"
)

// Job is the runner's view of a PublishJob row.
type Job struct {
	ID       string
	TenantID string
	// AssetTenant is the business that owns the video file: TenantID, or the source of a video
	// shared with it (videoshare); "" means TenantID.
	AssetTenant string
	AssetID     string // the approved video asset the post was scheduled with
	AccountID   string
	Platform    string
	Status      string
	Attempts    int
	Post        Post
	Video       Video
	State       UploadState
	FinishedAt  time.Time // when Finish succeeded; bounds the processing wait
	ExternalID  string
	Permalink   string
	Error       string
	ScheduledAt time.Time
}

// assetTenant is the business whose file the job posts.
func (j *Job) assetTenant() string {
	if j.AssetTenant != "" {
		return j.AssetTenant
	}
	return j.TenantID
}

// Store persists job progress. Save must write status, attempts, state, error, external id,
// permalink and scheduled_at in one statement, so a crash between chunks loses at most the chunk
// in flight.
type Store interface {
	Save(ctx context.Context, j *Job) error
}

// Accounts loads a connected account with its decrypted token.
type Accounts interface {
	Account(ctx context.Context, tenantID, accountID string) (Account, error)
}

// Switches says whether a platform is switched on (ProviderSetting publishing/<platform>).
type Switches interface {
	Enabled(ctx context.Context, platform string) bool
}

// Resumer is an adapter that can ask the platform how much of an interrupted upload arrived
// (YouTube). Adapters without it restart the chunk at the stored offset.
type Resumer interface {
	Resume(ctx context.Context, acct Account, v Video, st UploadState) (UploadState, error)
}

// Runner limits.
const (
	MaxAttempts      = 5
	ProcessingPoll   = 30 * time.Second
	ProcessingMaxAge = 2 * time.Hour
)

// Runner moves one job forward each time Step is called. It never posts twice: the dedupe_key
// stops a second job for the same asset and account, and a job that already has an external id
// from Finish only polls Status.
type Runner struct {
	Adapters map[string]Adapter
	Store    Store
	Accounts Accounts
	Switches Switches
	Now      func() time.Time
	// Reframer makes the 9:16 copy of a landscape or square ad for a vertical platform; nil posts
	// the video as it is (preflight then refuses a shape the platform cannot take).
	Reframer Reframer
	// PhotoFitter makes a poster's Instagram fit copy (photo_fit.go); nil posts the poster as it is.
	PhotoFitter PhotoFitter
}

// WithReframer posts landscape and square ads to vertical platforms as their 9:16 copy.
func (r *Runner) WithReframer(rf Reframer) *Runner {
	r.Reframer = rf
	return r
}

func NewRunner(store Store, accounts Accounts, switches Switches, adapters ...Adapter) *Runner {
	m := make(map[string]Adapter, len(adapters))
	for _, a := range adapters {
		m[a.Platform()] = a
	}
	return &Runner{Adapters: m, Store: store, Accounts: accounts, Switches: switches, Now: time.Now}
}

// Step runs the job until it is published, failed, or has to wait (processing poll or a retry
// backoff, written to ScheduledAt). The returned error is only a Store failure; platform errors
// are recorded on the job.
func (r *Runner) Step(ctx context.Context, j *Job) error {
	switch j.Status {
	case StatusPublished, StatusFailed, StatusCancelled, StatusDeletedOnPlatform:
		return nil
	}
	ad, ok := r.Adapters[j.Platform]
	if !ok {
		return r.fail(ctx, j, fmt.Sprintf("%s is not a publishing platform", j.Platform))
	}
	if r.Switches != nil && !r.Switches.Enabled(ctx, j.Platform) {
		return r.fail(ctx, j, ErrDisabled.Error())
	}
	acct, err := r.Accounts.Account(ctx, j.TenantID, j.AccountID)
	if err != nil && j.WaitingInInbox() {
		return r.waitInbox(ctx, j) // the person has the video: not being able to look is no failure
	}
	if err != nil {
		// A token that could not be renewed: a refused grant needs a reconnect (the message is
		// what the integrations card reads), anything else is retried with backoff.
		var te *AccountTokenError
		if errors.As(err, &te) {
			if te.Reconnect {
				return r.fail(ctx, j, te.Error())
			}
			return r.retry(ctx, j, err)
		}
		return r.fail(ctx, j, "the connected account is gone or was disconnected; reconnect it and post again")
	}

	if j.Post.Media == MediaPhoto {
		return r.stepPhoto(ctx, j, ad, acct)
	}

	if j.Status == StatusPending {
		if j.Video.Bytes <= 0 || j.Video.URL == "" {
			return r.fail(ctx, j, "the video file is missing or its size is unknown; render it again")
		}
		keepShape := j.Post.YouTube != nil && j.Post.YouTube.KeepShape
		if r.Reframer != nil && j.AssetID != "" && !keepShape && needsReframe(j.Platform, j.Video) {
			// The copy is made as an async job: while it runs the post waits (no try used, the
			// job's own time limit bounds the wait); a failed encode backs off like any error.
			v, id, err := r.Reframer.Vertical(ctx, j.assetTenant(), j.AssetID)
			if errors.Is(err, ErrReframePending) {
				now := r.Now()
				if j.State.ReframeSince == nil {
					j.State.ReframeSince = &now
				}
				if now.Sub(*j.State.ReframeSince) > ReframeMaxWait {
					return r.fail(ctx, j, "the 9:16 version was not ready after 45 minutes; post again")
				}
				j.State.ReframeWaits++
				j.ScheduledAt = now.Add(reframeWait(j.State.ReframeWaits))
				return r.Store.Save(ctx, j)
			}
			j.State.ReframeWaits, j.State.ReframeSince = 0, nil
			if err != nil {
				return r.retry(ctx, j, err)
			}
			j.Video, j.State.VideoAssetID = v, id
		}
		if problems := Preflight(j.Platform, j.Video, j.Post, acct.Scopes, 0); len(problems) > 0 {
			return r.fail(ctx, j, strings.Join(problems, "; "))
		}
		st, err := ad.Start(ctx, acct, j.Video, j.Post)
		if err != nil {
			return r.retry(ctx, j, err)
		}
		j.State, j.Status = keepCopy(st, j.State), StatusUploading
		if err := r.Store.Save(ctx, j); err != nil {
			return err
		}
	}

	if j.Status == StatusUploading {
		if j.Attempts > 0 {
			if rs, ok := ad.(Resumer); ok && j.State.SessionURI != "" {
				st, err := rs.Resume(ctx, acct, j.Video, j.State)
				if err != nil {
					return r.retry(ctx, j, err)
				}
				j.State = keepCopy(st, j.State)
			}
		}
		for j.State.Offset < j.Video.Bytes {
			st, err := ad.Upload(ctx, acct, j.Video, j.State)
			if err != nil {
				return r.retry(ctx, j, err)
			}
			if st.Offset <= j.State.Offset {
				return r.retry(ctx, j, errors.New("the upload made no progress"))
			}
			j.State = keepCopy(st, j.State)
			if err := r.Store.Save(ctx, j); err != nil {
				return err
			}
		}
		st, err := ad.Finish(ctx, acct, j.Post, j.State)
		if err != nil {
			return r.retry(ctx, j, err)
		}
		j.State, j.Status, j.FinishedAt = keepCopy(st, j.State), StatusProcessing, r.Now()
		j.Attempts, j.Error = 0, ""
		if err := r.Store.Save(ctx, j); err != nil {
			return err
		}
	}

	// StatusProcessing: poll once; wait and come back if the platform is still working.
	res, err := ad.Status(ctx, acct, j.State)
	if res.Waiting || (err != nil && j.WaitingInInbox()) {
		return r.waitInbox(ctx, j)
	}
	if err != nil {
		return r.retry(ctx, j, err)
	}
	switch {
	case res.Done && res.Published:
		j.Status, j.ExternalID, j.Permalink, j.Error = StatusPublished, res.ExternalID, res.Permalink, ""
		return r.Store.Save(ctx, j)
	case res.Done:
		return r.fail(ctx, j, res.Error)
	}
	if !j.FinishedAt.IsZero() && r.Now().Sub(j.FinishedAt) > ProcessingMaxAge {
		return r.fail(ctx, j, "the platform was still processing the video after 2 hours; check the account and post again")
	}
	j.ScheduledAt = r.Now().Add(ProcessingPoll)
	return r.Store.Save(ctx, j)
}

// stepPhoto posts a picture in one call. The job is marked uploading before the call, so a
// crash after the platform took it never starts a second post on its own: a job found uploading
// is failed with a note to check the page, the way a lost video upload is retried by hand.
func (r *Runner) stepPhoto(ctx context.Context, j *Job, ad Adapter, acct Account) error {
	pp, ok := ad.(PhotoPoster)
	if !ok {
		return r.fail(ctx, j, title(j.Platform)+" takes videos only; make a short video of this poster to post it there")
	}
	if j.Status == StatusUploading {
		return r.fail(ctx, j, "the picture may already be on "+title(j.Platform)+"; check the page before posting it again")
	}
	if j.Video.URL == "" {
		return r.fail(ctx, j, "the picture file is missing; make the poster again")
	}
	// A poster outside Instagram's shapes goes as its fit copy (photo_fit.go); best effort, so a
	// copy that cannot be made leaves the preflight's plain refusal.
	var fitErr error
	if r.PhotoFitter != nil && j.Platform == Instagram && j.AssetID != "" && !instagramFits(j.Video.Width, j.Video.Height) {
		var v Video
		var id string
		if v, id, fitErr = r.PhotoFitter.ForInstagram(ctx, j.assetTenant(), j.AssetID); fitErr == nil {
			j.Video, j.State.VideoAssetID = v, id
		}
	}
	if problems := Preflight(j.Platform, j.Video, j.Post, acct.Scopes, 0); len(problems) > 0 {
		if fitErr != nil {
			problems = append(problems, "the Instagram copy could not be made ("+fitErr.Error()+")")
		}
		return r.fail(ctx, j, strings.Join(problems, "; "))
	}
	j.Status = StatusUploading
	if err := r.Store.Save(ctx, j); err != nil {
		return err
	}
	res, err := pp.PostPhoto(ctx, acct, j.Video, j.Post)
	if err != nil {
		// Nothing was posted (the platform refused): try again with backoff, from the start.
		j.Status = StatusPending
		return r.retry(ctx, j, err)
	}
	if !res.Published {
		return r.fail(ctx, j, res.Error)
	}
	j.Status, j.ExternalID, j.Permalink, j.Error, j.Attempts = StatusPublished, res.ExternalID, res.Permalink, "", 0
	return r.Store.Save(ctx, j)
}

// ReframeMaxWait bounds how long a post waits for its reshaped copy: marketflow-ai's job budget
// (30 minutes) plus room for a busy pod (429) and a restarted job.
const ReframeMaxWait = 45 * time.Minute

// reframeWaitCap is the longest single wait between reads of the copy's job: 30 s, so a post
// waiting on a finished copy goes out within half a minute (owner 2026-12-02: post now is now).
const reframeWaitCap = 30 * time.Second

// reframeWait is the n-th wait for the copy: ReframePoll doubling to reframeWaitCap, plus up to
// 20% jitter so posts waiting on one busy pod do not ask again in step.
func reframeWait(n int) time.Duration {
	d := ReframePoll
	for i := 1; i < n && d < reframeWaitCap; i++ {
		d *= 2
	}
	if d > reframeWaitCap {
		d = reframeWaitCap
	}
	return d + time.Duration(rand.Int64N(int64(d/5)+1))
}

// keepCopy carries the reshaped copy's id into an adapter's new state: adapters only know their
// own platform's fields, and a resumed upload must keep sending the same file.
func keepCopy(next, prev UploadState) UploadState {
	if next.VideoAssetID == "" {
		next.VideoAssetID = prev.VideoAssetID
	}
	return next
}

// retry records a platform error and backs off (1, 2, 4, 8 minutes); the fifth error fails the
// job. An expired YouTube session clears the state so the next attempt starts over.
func (r *Runner) retry(ctx context.Context, j *Job, cause error) error {
	if isFinal(cause) {
		return r.fail(ctx, j, cause.Error())
	}
	j.Attempts++
	j.Error = cause.Error()
	if errors.Is(cause, ErrSessionExpired) {
		j.State, j.Status = UploadState{}, StatusPending
	}
	if j.Attempts >= MaxAttempts {
		return r.fail(ctx, j, fmt.Sprintf("gave up after %d tries: %s", j.Attempts, cause))
	}
	j.ScheduledAt = r.Now().Add(time.Minute << (j.Attempts - 1))
	return r.Store.Save(ctx, j)
}

func (r *Runner) fail(ctx context.Context, j *Job, msg string) error {
	j.Status, j.Error = StatusFailed, msg
	return r.Store.Save(ctx, j)
}
