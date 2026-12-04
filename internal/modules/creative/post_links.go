package creative

import (
	"context"
	"strings"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/platform/postcaption"
)

// Per-platform post links (owner, 2026-11-29). A link in a caption is clickable only on some
// platforms: YouTube Shorts (since 2023), Instagram and TikTok captions never make one clickable,
// and Facebook Reels captions do not either (MarketFlow posts Facebook video as Reels). So each
// platform's caption gets its own short link (click tracking per platform, utm_source = the
// platform) inside a CTA line that sends people to the profile link ("Link in bio") and spells the
// short link out for typing. Paid boosts and Run ads keep their CTA buttons with the full link
// (PostKit.AdLink), untouched here.

// PostLinkKeyPrefix + platform is "off" to leave that platform's caption link as written; a
// tenant row wins over the platform row. Default on.
const PostLinkKeyPrefix = "publishing.post_link."

// PostLinkCTAKeyPrefix + platform is that platform's link line, with {link} where the short link
// goes; a tenant row wins over the platform row. The defaults are in DefaultPostLinkCTA.
const PostLinkCTAKeyPrefix = "publishing.post_link_cta."

// DefaultPostLinkCTA is each platform's line when service_config has none. A platform not listed
// gets the short link alone.
var DefaultPostLinkCTA = map[string]string{
	"youtube":   "Link in bio, or type {link}",
	"instagram": "Link in bio, or type {link}",
	"tiktok":    "Link in bio, or type {link}",
	"facebook":  "Link on our Page, or type {link}",
}

// postLinkPlatforms are the platforms MarketFlow posts organically to (publishing.Platform*).
var postLinkPlatforms = []string{"facebook", "instagram", "tiktok", "youtube"}

// PostLinkCTA is a tenant's link line template for a platform, or "" when that platform's post
// link is switched off.
func PostLinkCTA(ctx context.Context, db *ent.Client, tenantID uuid.UUID, platform string) string {
	platform = strings.ToLower(strings.TrimSpace(platform))
	if strings.EqualFold(svcconfigOr(ctx, db, tenantID, PostLinkKeyPrefix+platform, "on"), "off") {
		return ""
	}
	tpl := svcconfigOr(ctx, db, tenantID, PostLinkCTAKeyPrefix+platform, DefaultPostLinkCTA[platform])
	if tpl == "" {
		tpl = postcaption.LinkPlaceholder
	}
	return tpl
}

// platformLink is the link line one platform's caption carries in place of the generic link, and
// ok false when that platform keeps the caption as written (switched off, or no landing page).
func (k *PostKit) platformLink(ctx context.Context, b *ent.CreativeBrief, platform string) (string, bool) {
	tpl := PostLinkCTA(ctx, k.Svc.db, b.TenantID, platform)
	if tpl == "" {
		return "", false
	}
	target := k.Landing(ctx, b, strings.ToLower(platform), "social")
	if target == "" {
		return "", false
	}
	shown := target
	if code, err := k.shortCode(ctx, b, target, "Post on "+platformTitle(platform)); err == nil {
		shown = strings.TrimRight(k.Base, "/") + "/s/" + code
		if !strings.EqualFold(platform, "youtube") {
			// YouTube makes a link with its scheme clickable in a long video's description
			// (never in a Short's); elsewhere the bare form is shorter to type.
			shown = bareURL(shown)
		}
	} else {
		// The full tagged link still works; it is only longer to type.
		k.Svc.logger.Warn("short link for a post not made", zap.String("brief_id", b.ID.String()), zap.String("platform", platform), zap.Error(err))
	}
	return postcaption.LinkLine(tpl, shown), true
}

// platformLinkPreview is the line each platform's post will carry, for the post dialog.
func (k *PostKit) platformLinkPreview(ctx context.Context, b *ent.CreativeBrief) map[string]string {
	out := map[string]string{}
	for _, p := range postLinkPlatforms {
		if line, ok := k.platformLink(ctx, b, p); ok {
			out[p] = line
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// PlatformCaption is caption as posted to platform: the ad's generic post link (PostPreset.LeadURL)
// becomes that platform's link line. A caption without the generic link (the person removed or
// changed it) is posted as written, and so is any caption when something cannot be read.
func (k *PostKit) PlatformCaption(ctx context.Context, tenantID, versionID uuid.UUID, platform, caption string) string {
	v, err := k.Svc.version(ctx, tenantID, versionID)
	if err != nil {
		return caption
	}
	b, err := k.Svc.brief(ctx, tenantID, v.BriefID)
	if err != nil {
		return caption
	}
	// Every platform's post ends with its own hashtags (post_tune.go), whatever happens to the link.
	generic := k.Landing(ctx, b, "social", "social")
	if generic == "" || !strings.Contains(caption, generic) {
		return k.tune(ctx, b, platform, caption)
	}
	line, ok := k.platformLink(ctx, b, platform)
	if !ok {
		return k.tune(ctx, b, platform, caption)
	}
	return k.tune(ctx, b, platform, strings.Replace(caption, generic, line, 1))
}

func platformTitle(p string) string {
	switch strings.ToLower(p) {
	case "youtube":
		return "YouTube"
	case "tiktok":
		return "TikTok"
	case "":
		return ""
	}
	return strings.ToUpper(p[:1]) + strings.ToLower(p[1:])
}
