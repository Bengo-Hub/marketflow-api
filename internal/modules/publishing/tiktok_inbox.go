package publishing

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	entsql "entgo.io/ent/dialect/sql"
	"entgo.io/ent/dialect/sql/sqljson"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/predicate"
	"github.com/bengobox/marketflow-api/internal/ent/publishjob"
)

// The TikTok inbox: MarketFlow uploads the video, TikTok puts a message in the person's Inbox, and
// they finish the post in the TikTok app. It needs the video.upload permission, which every
// connected account gives, and no Content Posting audit. TikTok takes no caption and no settings
// this way, so the person pastes the caption; the email and the calendar carry it
// (https://developers.tiktok.com/doc/content-posting-api-reference-upload-video, read 2027-01-02).

const (
	tiktokDirectPath = "/v2/post/publish/video/init/"
	tiktokInboxPath  = "/v2/post/publish/inbox/video/init/"
	tiktokInboxScope = "video.upload"
)

// InboxMaxWait is how long a post waits for the person to finish it in the TikTok app.
const InboxMaxWait = 7 * 24 * time.Hour

// inboxOverdue ends a post the person never finished. TikTok may not have told us, so it says both.
const inboxOverdue = "The video waited 7 days in the Inbox of your TikTok app and TikTok did not report it as posted. " +
	"If you posted it, delete this line. If not, press Try again and the video goes to your Inbox once more."

// inboxFull is TikTok's limit of five videos a day that wait in one inbox.
const inboxFull = "Five videos already wait in the Inbox of your TikTok app, and TikTok allows no more in one day. " +
	"Open TikTok, tap Inbox, post or remove the waiting ones, then press Try again."

// inboxReconnect is a TikTok connection without the permission to upload videos.
const inboxReconnect = "MarketFlow may not upload videos to this TikTok account. Connect TikTok again and leave every permission switched on, then press Try again."

// finalError is a refusal that another try cannot change, so the runner does not repeat it.
type finalError string

func (e finalError) Error() string { return string(e) }

// startInbox opens an upload to the person's TikTok inbox.
func (t *TikTokDirect) startInbox(ctx context.Context, a Account, v Video) (UploadState, error) {
	if len(a.Scopes) > 0 && !slices.Contains(a.Scopes, tiktokInboxScope) {
		return UploadState{}, finalError(inboxReconnect)
	}
	st, err := t.open(ctx, a, v, tiktokInboxPath, nil)
	if err != nil {
		switch {
		case strings.Contains(err.Error(), "spam_risk_too_many_pending_share"):
			return UploadState{}, finalError(inboxFull)
		case strings.Contains(err.Error(), "scope_not_authorized"):
			return UploadState{}, finalError(inboxReconnect)
		}
		return UploadState{}, err
	}
	st.Inbox = true
	return st, nil
}

// inboxPoll is the wait between two looks at a post that waits for the person. TikTok's webhook
// makes the job due at once; this is for when it does not arrive.
func inboxPoll(waited time.Duration) time.Duration {
	if waited < 2*time.Hour {
		return 5 * time.Minute
	}
	return time.Hour
}

// WaitingInInbox says whether the post waits for the person in the TikTok app.
func (j *Job) WaitingInInbox() bool {
	return j.Status == StatusProcessing && j.State.InboxSince != nil
}

// WaitingInTikTok is WaitingInInbox for a stored row.
func WaitingInTikTok(row *ent.PublishJob) bool {
	up, _ := row.Metadata["upload"].(map[string]any)
	since, _ := up["inbox_since"].(string)
	return row.Status == StatusProcessing && since != ""
}

// inInbox matches posts whose video TikTok delivered to the person's inbox.
func inInbox() predicate.PublishJob {
	return func(s *entsql.Selector) {
		s.Where(sqljson.HasKey(publishjob.FieldMetadata, sqljson.Path("upload", "inbox_since")))
	}
}

// waitInbox keeps a post waiting for the person, or ends it after InboxMaxWait.
func (r *Runner) waitInbox(ctx context.Context, j *Job) error {
	now := r.Now()
	if j.State.InboxSince == nil {
		j.State.InboxSince = &now
	}
	waited := now.Sub(*j.State.InboxSince)
	if waited > InboxMaxWait {
		return r.fail(ctx, j, inboxOverdue)
	}
	j.Attempts, j.Error = 0, ""
	j.ScheduledAt = now.Add(inboxPoll(waited))
	return r.Store.Save(ctx, j)
}

// isFinal reports whether err is a refusal that another try cannot change.
func isFinal(err error) bool {
	var fe finalError
	return errors.As(err, &fe)
}
