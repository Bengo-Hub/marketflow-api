package publishing

import (
	"context"
	"strings"
	"sync"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
)

// TikTok approves an app twice. App review makes it live and grants its permissions. The Content
// Posting API audit is separate: until it passes, TikTok takes a direct post only from a private
// account and only as Only me, and refuses anything else with
// unaudited_client_can_only_post_to_private_accounts
// (https://developers.tiktok.com/doc/content-sharing-guidelines, read 2027-01-02). Sending the
// video to the person's TikTok inbox has no such limit, so a refused post goes there
// (tiktok_inbox.go) and the person posts it with one tap.
//
// Nobody has to switch anything when the audit passes: every post tries the direct way first, and
// the platform row publishing.tiktok.audited keeps what TikTok last answered. The post dialog and
// the alert to the platform's admins read it.

// KeyTikTokAudited is the platform row that holds what TikTok last answered: false after it refused
// a public post as unaudited, true after it took one.
const KeyTikTokAudited = "publishing.tiktok.audited"

// TikTokUnauditedCode is TikTok's error code for a post an unaudited app may not make.
const TikTokUnauditedCode = "unaudited_client_can_only_post_to_private_accounts"

// tiktokUserCapCode is TikTok's answer once an unaudited app has posted for its five people of the
// day. The inbox is not counted there, so such a post goes to the inbox too.
const tiktokUserCapCode = "reached_active_user_cap"

// TikTokAuditURL is TikTok's form for the audit (sign-in with the developer account needed).
const TikTokAuditURL = "https://developers.tiktok.com/application/content-posting-api"

// TikTokUnauditedNote is the dialog's explanation while TikTok has not audited the app.
const TikTokUnauditedNote = "TikTok has not finished its own check of MarketFlow yet. Until then your video goes to the Inbox of your TikTok app: " +
	"tap TikTok's message there and press Post. We email you when it is there. Once TikTok is done, your choices below are used and it posts by itself."

// tiktokUnauditedReason is the plain reason when TikTok refuses a post for that after it took it.
const tiktokUnauditedReason = "TikTok has not finished its check of MarketFlow yet, so it did not take this post the direct way. " +
	"Press Try again: the video then goes to the Inbox of your TikTok app, where you post it with one tap."

// TikTokAudited reads the platform row: true, on or yes once TikTok took a public post.
func TikTokAudited(ctx context.Context, db *ent.Client) bool {
	if db == nil {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(svcconfig.Value(ctx, db, uuid.Nil, KeyTikTokAudited))) {
	case "true", "on", "yes", "1":
		return true
	}
	return false
}

// unauditedInfo tells the post dialog that a post goes to the TikTok inbox for now. The person still
// makes every choice, because they are used the moment TikTok takes the direct post.
func unauditedInfo(info CreatorInfo) CreatorInfo {
	info.Unaudited, info.Note = true, TikTokUnauditedNote
	return info
}

// needsInbox says whether TikTok refused a direct post because the app is not audited.
func needsInbox(err error) bool {
	return err != nil && (strings.Contains(err.Error(), TikTokUnauditedCode) || strings.Contains(err.Error(), tiktokUserCapCode))
}

// tiktokPlain replaces TikTok's unaudited refusal with what to do about it; other text is kept.
func tiktokPlain(msg string) string {
	if strings.Contains(msg, TikTokUnauditedCode) {
		return tiktokUnauditedReason
	}
	return msg
}

// KeyTikTokDefaultPrivacy is the platform key for the privacy level of a TikTok post made without
// the person's choices (the autopilot): PUBLIC_TO_EVERYONE, MUTUAL_FOLLOW_FRIENDS,
// FOLLOWER_OF_CREATOR or SELF_ONLY. Unset keeps MF_PUBLISHING_TIKTOK_PRIVACY (SELF_ONLY when that
// is unset too).
const KeyTikTokDefaultPrivacy = "publishing.tiktok.default_privacy"

// TikTokDefaultPrivacy reads publishing.tiktok.default_privacy ("" when unset or not a level).
func TikTokDefaultPrivacy(ctx context.Context, db *ent.Client) string {
	if db == nil {
		return ""
	}
	v := strings.ToUpper(strings.TrimSpace(svcconfig.Value(ctx, db, uuid.Nil, KeyTikTokDefaultPrivacy)))
	for _, l := range tiktokPrivacyLevels {
		if v == l {
			return v
		}
	}
	return ""
}

// WithAudited reads publishing.tiktok.default_privacy at post time, and writes what TikTok answers
// about the audit to publishing.tiktok.audited. changed runs once for each change (nil skips it).
func (t *TikTokDirect) WithAudited(db *ent.Client, changed func(ctx context.Context, passed bool)) *TikTokDirect {
	t.DefaultPrivacy = func(ctx context.Context) string { return TikTokDefaultPrivacy(ctx, db) }
	var mu sync.Mutex // two posts at the same moment report one change
	t.Learned = func(ctx context.Context, passed bool) {
		mu.Lock()
		defer mu.Unlock()
		if TikTokAudited(ctx, db) == passed {
			return
		}
		v := "false"
		if passed {
			v = "true"
		}
		if err := svcconfig.SetPlatform(ctx, db, KeyTikTokAudited, v,
			"What TikTok last answered: false after it refused a public post as unaudited, true after it took one. MarketFlow sets it."); err != nil {
			return // the next post reports it again
		}
		if changed != nil {
			changed(ctx, passed)
		}
	}
	return t
}
