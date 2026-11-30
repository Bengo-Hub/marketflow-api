package publishing

import (
	"context"
	"errors"
	"strings"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
)

// Before TikTok audits an app for the Content Posting API, TikTok accepts a post only when the
// TikTok account is private and privacy_level is SELF_ONLY; anything else is refused with
// unaudited_client_can_only_post_to_private_accounts (seen 2026-11-30). The platform row
// publishing.tiktok.audited says whether MarketFlow passed that audit (default false): until it
// does, every TikTok post goes out as SELF_ONLY ("Only me") and the post dialog offers only that.

// KeyTikTokAudited is the platform service config key (true once TikTok audited MarketFlow).
const KeyTikTokAudited = "publishing.tiktok.audited"

// TikTokUnauditedCode is TikTok's error code for a post an unaudited app may not make.
const TikTokUnauditedCode = "unaudited_client_can_only_post_to_private_accounts"

// TikTokUnauditedNote is the dialog's one-line explanation while the app is not audited.
const TikTokUnauditedNote = "TikTok has not reviewed MarketFlow yet, so posts go out as Only me. Set your TikTok account to private first."

// tiktokUnauditedReason is the plain reason shown when TikTok refuses a post for that.
const tiktokUnauditedReason = "TikTok has not reviewed MarketFlow yet, so it only takes posts to a private TikTok account, " +
	"seen by Only me. In the TikTok app open Profile, the menu, Settings and privacy, Privacy, turn on Private account, then post again."

// TikTokAudited reads the platform setting: true, on or yes once TikTok audited the app.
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

// errBrandedNeedsAudit is branded content before the audit: TikTok refuses it as Only me.
var errBrandedNeedsAudit = errors.New("branded content has to be public on TikTok, which TikTok allows only after it has reviewed MarketFlow; turn off Branded content to post as Only me")

// unauditedPost makes a post private for an app TikTok has not audited: privacy SELF_ONLY, the
// person's other choices kept. Branded content cannot be private, so it is refused.
func unauditedPost(p Post) (Post, error) {
	o := TikTokOptions{AllowComment: !p.DisableComments, AllowDuet: true, AllowStitch: true}
	if p.TikTok != nil {
		o = *p.TikTok
	}
	if o.BrandContent {
		return p, errBrandedNeedsAudit
	}
	o.PrivacyLevel = "SELF_ONLY"
	p.TikTok = &o
	return p, nil
}

// unauditedOptions limits a creator's privacy levels to Only me while the app is not audited.
func unauditedOptions(info CreatorInfo) CreatorInfo {
	info.PrivacyLevels = []string{"SELF_ONLY"}
	info.Unaudited, info.Note = true, TikTokUnauditedNote
	return info
}

// tiktokPlain replaces TikTok's unaudited refusal with what to do about it; other text is kept.
func tiktokPlain(msg string) string {
	if strings.Contains(msg, TikTokUnauditedCode) {
		return tiktokUnauditedReason
	}
	return msg
}

// KeyTikTokDefaultPrivacy is the platform key for the privacy level of a TikTok post made without
// the person's choices (the autopilot), used only once the app is audited: PUBLIC_TO_EVERYONE,
// MUTUAL_FOLLOW_FRIENDS, FOLLOWER_OF_CREATOR or SELF_ONLY. Unset keeps MF_PUBLISHING_TIKTOK_PRIVACY
// (SELF_ONLY when that is unset too).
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

// WithAudited reads publishing.tiktok.audited and publishing.tiktok.default_privacy at post time,
// so flipping either needs no restart.
func (t *TikTokDirect) WithAudited(db *ent.Client) *TikTokDirect {
	t.Audited = func(ctx context.Context) bool { return TikTokAudited(ctx, db) }
	t.DefaultPrivacy = func(ctx context.Context) string { return TikTokDefaultPrivacy(ctx, db) }
	return t
}
