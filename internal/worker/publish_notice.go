package worker

import (
	"context"
	"fmt"
	"strings"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/modules/adsmanager"
	"github.com/bengobox/marketflow-api/internal/modules/publishing"
	"github.com/bengobox/marketflow-api/internal/notifications"
	"github.com/google/uuid"
	"go.uber.org/zap"
)

// PublishFailureNotice emails the tenant's admins when a scheduled post fails for good (Sprint
// 16), so a video meant for a launch day is not silently missing, and when an ad stops while it is
// being set up (Launch). One email per failure: the idempotency key is the job id and its
// scheduled_at, which a retry from the calendar moves, so a retried job that fails again is reported
// again but a redelivered save is not.
type PublishFailureNotice struct {
	db     *ent.Client
	notif  *notifications.Client
	appURL string
	logger *zap.Logger
}

func NewPublishFailureNotice(db *ent.Client, notif *notifications.Client, appURL string, logger *zap.Logger) *PublishFailureNotice {
	return &PublishFailureNotice{db: db, notif: notif, appURL: appURL, logger: logger.Named("publish-notice")}
}

// Notify is the publishing worker's failure hook.
func (n *PublishFailureNotice) Notify(ctx context.Context, j *publishing.Job) {
	tid, err := uuid.Parse(j.TenantID)
	if err != nil {
		return
	}
	n.tell(ctx, tid, "publish_failed", fmt.Sprintf("publish-failed-%s-%d", j.ID, j.ScheduledAt.Unix()), "A scheduled post did not go out", "/studio/calendar",
		fmt.Sprintf("A video could not be posted to %s.\n\nReason: %s\n\nYou can try again from the posting calendar: ", publishing.Title(j.Platform), j.Error))
}

// Launch is the ads launcher's failure hook. Everything of the ad is paused on Meta, so without this
// the owner sees a "paused" campaign and no reason (owner, 2026-12-28).
func (n *PublishFailureNotice) Launch(ctx context.Context, f adsmanager.FailedLaunch) {
	next := "Start a new boost from the Studio. The ad's page: "
	if f.CanRetry {
		next = "Open it and press Try again. MarketFlow carries on from where it stopped: "
	}
	n.tell(ctx, f.TenantID, "ad_launch_failed", fmt.Sprintf("ad-launch-failed-%s-%d", f.CampaignID, f.At.Unix()), "Your ad did not start", "/campaigns/"+f.CampaignID.String(),
		fmt.Sprintf("MarketFlow could not finish setting up your ad \"%s\". It is not running and nothing was spent.\n\n%s\n\n%s", f.Name, whatToDo(f), next))
}

// whatToDo is the reason of a failed ad with its steps and the pages they are done on; the provider's
// own words only when nothing better is known.
func whatToDo(f adsmanager.FailedLaunch) string {
	if f.Remedy == nil {
		return "Reason: " + f.Reason
	}
	var b strings.Builder
	b.WriteString("Reason: " + f.Remedy.Title + ". " + f.Remedy.Text + "\n\nWhat to do:")
	for i, s := range f.Remedy.Steps {
		fmt.Fprintf(&b, "\n%d. %s", i+1, s)
	}
	for _, l := range f.Remedy.Links {
		if l.URL != "" { // MarketFlow's own pages are reached from the ad's page below
			b.WriteString("\n\n" + l.Label + ": " + l.URL)
		}
	}
	return b.String()
}

// tell emails every admin of the tenant once per key. body ends with the link to path in the app.
func (n *PublishFailureNotice) tell(ctx context.Context, tid uuid.UUID, kind, key, subject, path, body string) {
	if n.notif == nil {
		return
	}
	emails, err := tenantAdminEmails(ctx, n.db, tid, tokenNoticeRoles)
	if err != nil || len(emails) == 0 {
		n.logger.Warn("no admin to tell", zap.String("kind", kind), zap.String("tenant", tid.String()), zap.Error(err))
		return
	}
	link := n.appURL + path
	if t, err := n.db.Tenant.Get(ctx, tid); err == nil && t.Slug != "" {
		link = n.appURL + "/" + t.Slug + path
	}
	for _, email := range emails {
		err := n.notif.Send(ctx, tid.String(), notifications.Message{
			Channel:        "email",
			Recipient:      email,
			Subject:        subject,
			Body:           body + link,
			Metadata:       map[string]string{"source": "marketflow-worker", "kind": kind},
			IdempotencyKey: key + "-" + email,
		})
		if err != nil {
			n.logger.Warn("notice not sent", zap.String("kind", kind), zap.String("tenant", tid.String()), zap.Error(err))
		}
	}
}
