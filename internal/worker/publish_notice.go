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

// Lifted tells the owner that Facebook takes their ads again, once for each ad that waited and each
// refusal (f.At). MarketFlow does not start the ad: they may have made it by hand meanwhile.
func (n *PublishFailureNotice) Lifted(ctx context.Context, f adsmanager.FailedLaunch) {
	n.tell(ctx, f.TenantID, "ad_hold_lifted", fmt.Sprintf("ad-hold-lifted-%s-%d", f.CampaignID, f.At.Unix()), "Facebook lets you make ads again", "/campaigns/"+f.CampaignID.String(),
		fmt.Sprintf("Your ad \"%s\" can start now. MarketFlow asked Facebook with a test that makes no ad, and it passed. Nothing was spent.\n\n"+
			"Open the ad and press Try again. It carries on from where it stopped and gets its full number of days.\n\n"+
			"Did you make the same ad by hand in Ads Manager meanwhile? Then leave this one, so you do not pay for both.\n\nYour ad: ", f.Name))
}

// Limit tells the owner that an ad account can spend nothing more and their ads have stopped: once a
// week for each limit, or each amount of money loaded, as long as an ad waits for it.
func (n *PublishFailureNotice) Limit(ctx context.Context, s LimitStop) {
	names := make([]string, len(s.Ads))
	for i, a := range s.Ads {
		names[i] = "\"" + a + "\""
	}
	year, week := s.At.ISOWeek()
	if s.Prepaid {
		steps := adsmanager.AddMoneySteps(s.Currency, 0, s.Tax)
		n.tell(ctx, s.TenantID, "ad_account_money", fmt.Sprintf("ad-money-%s-%d-%d-%d", s.Account.ID, s.Total, year, week),
			"Your ads have stopped: add money on Meta", "/campaigns",
			fmt.Sprintf("You pay Meta before your ads run. The %s %d loaded so far on the ad account \"%s\" is spent, so Meta shows none of these ads:\n%s\n\n"+
				"Nothing is wrong with the ads.\n\nWhat to do:\n"+
				"1. Open Meta billing and check that this ad account is chosen: %s\n"+
				"2. %s\n\n"+
				"There is no limit to raise on this account, only money to add. Once it is there, Meta shows the ads again, each with the budget you gave it.\n\nYour ads: ",
				s.Currency, s.Total, s.Account.DisplayName, strings.Join(names, "\n"), adsmanager.BillingURL(s.Account.ExternalID), steps[1]))
		return
	}
	n.tell(ctx, s.TenantID, "ad_account_limit", fmt.Sprintf("ad-limit-%s-%d-%d-%d", s.Account.ID, s.Total, year, week),
		"Meta has stopped your ads: the account's limit is used up", "/settings/ads-setup",
		fmt.Sprintf("The ad account \"%s\" has its own spending limit on Meta, %s %d, and it is used up. Meta shows none of these ads until the limit is higher:\n%s\n\n"+
			"Nothing is wrong with the ads, and nothing more is spent.\n\nWhat to do:\n"+
			"1. Open the page below, choose Meta and this ad account, find \"Account spending limit\" and press \"Raise the limit\".\n"+
			"2. Or do it on Meta: find \"Account spending limit\" and press Edit.\n   Meta billing: %s\n\n"+
			"Meta needs about 15 minutes for a change. Then it shows the ads again, each with the budget you gave it.\n\nRaise it in MarketFlow: ",
			s.Account.DisplayName, s.Currency, s.Total, strings.Join(names, "\n"), adsmanager.BillingURL(s.Account.ExternalID)))
}

// whatToDo is the reason of a failed ad with its steps and the pages they are done on; the provider's
// own words only when nothing better is known.
func whatToDo(f adsmanager.FailedLaunch) string {
	if f.Remedy == nil {
		return "Reason: " + f.Reason
	}
	var b strings.Builder
	b.WriteString("Reason: " + f.Remedy.Title + ". " + f.Remedy.Text)
	if s := f.Remedy.Said; s != nil {
		b.WriteString("\n\n" + s.By + "'s own words: " + s.Message)
		if s.Code != 0 {
			fmt.Fprintf(&b, " (error %d)", s.Code)
		}
	}
	b.WriteString("\n\nWhat to do:")
	// A link stands under its step, one of no step below them all. MarketFlow's own pages are reached
	// from the ad's page at the end of the mail.
	links := func(step int, before string) {
		for _, l := range f.Remedy.Links {
			if l.URL != "" && l.Step == step {
				b.WriteString(before + l.Label + ": " + l.URL)
			}
		}
	}
	for i, s := range f.Remedy.Steps {
		fmt.Fprintf(&b, "\n%d. %s", i+1, s)
		links(i+1, "\n   ")
	}
	links(0, "\n\n")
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
