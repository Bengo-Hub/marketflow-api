package worker

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent/connectedaccount"
	"github.com/bengobox/marketflow-api/internal/modules/publishing"
)

// Waiting tells the business that TikTok put a video in the Inbox of their TikTok app and they have
// to finish the post there. TikTok takes no caption and no settings this way, so the email carries
// them. One email for each delivery: the key holds TikTok's publish id.
func (n *PublishFailureNotice) Waiting(ctx context.Context, j *publishing.Job) {
	tid, err := uuid.Parse(j.TenantID)
	if err != nil {
		return
	}
	account := ""
	if aid, err := uuid.Parse(j.AccountID); err == nil && n.db != nil {
		if a, err := n.db.ConnectedAccount.Query().
			Where(connectedaccount.IDEQ(aid), connectedaccount.TenantIDEQ(tid)).Only(ctx); err == nil {
			account = strings.TrimSpace(a.DisplayName)
		}
	}
	n.tell(ctx, tid, "tiktok_inbox", fmt.Sprintf("tiktok-inbox-%s-%s", j.ID, j.State.ExternalID),
		"Your TikTok video is ready, please press Post in TikTok", "/studio/calendar", tiktokInboxText(j, account))
}

// tiktokInboxText is the email's text, ending before the link to the calendar.
func tiktokInboxText(j *publishing.Job, account string) string {
	app := "Open the TikTok app on your phone."
	if account != "" {
		app = fmt.Sprintf("Open the TikTok app on your phone, signed in as %s.", account)
	}
	steps := []string{app, "Tap Inbox at the bottom, then tap TikTok's message about your video."}
	caption := strings.TrimSpace(j.Post.Caption)
	if caption != "" {
		steps = append(steps, "Copy the caption below and paste it there.")
	}
	if j.Post.AIGenerated {
		steps = append(steps, "Tap More options and switch on \"AI-generated content\". TikTok asks for it on videos made with AI.")
	}
	if o := j.Post.TikTok; o != nil && (o.BrandOrganic || o.BrandContent) {
		kind := "\"Your brand\""
		if o.BrandContent {
			kind = "\"Branded content\""
		}
		steps = append(steps, "In More options switch on \"Disclose post content\" and choose "+kind+".")
	}
	steps = append(steps, "Choose who can watch it, then tap Post.")

	var b strings.Builder
	b.WriteString("Your video is in your TikTok app. It is not public yet: you put it online with one tap.\n\n")
	for i, s := range steps {
		fmt.Fprintf(&b, "%d. %s\n", i+1, s)
	}
	if caption != "" {
		b.WriteString("\nThe caption:\n\n" + caption + "\n")
	}
	b.WriteString("\nMarketFlow shows the post as published once TikTok tells us. Why this way: TikTok has not finished its own check of MarketFlow yet. " +
		"After that your videos post by themselves.\n\nYour posting calendar: ")
	return b.String()
}

// TikTokAudit tells the platform's admins when TikTok starts or stops treating MarketFlow as audited.
func (a *PlatformAlert) TikTokAudit(ctx context.Context, passed bool) {
	day := time.Now().UTC().Format("2006-01-02")
	if passed {
		a.Send(ctx, "TikTok now takes public posts from MarketFlow",
			"TikTok took a public post from MarketFlow, so its Content Posting audit has passed. Videos post by themselves from now on. Nothing has to be changed.",
			"tiktok_audit", "passed-"+day)
		return
	}
	a.Send(ctx, "TikTok has not audited MarketFlow for posting yet",
		"TikTok refused a public post from MarketFlow because the app is not audited for the Content Posting API. This is a second approval, apart from the app review that makes the app Live.\n\n"+
			"Until it passes, a video goes to the Inbox of the person's TikTok app and they press Post there.\n\n"+
			"What to do: sign in to TikTok for Developers, open "+publishing.TikTokAuditURL+" and send the form, or check how far the request is. "+
			"When TikTok approves it, nothing has to be changed in MarketFlow: the next public post goes through by itself.",
		"tiktok_audit", "refused-"+day)
}
