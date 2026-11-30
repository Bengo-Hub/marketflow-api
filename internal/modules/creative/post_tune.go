package creative

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"time"
	"unicode/utf16"

	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/platform/postcaption"
	"github.com/bengobox/marketflow-api/internal/platform/posttune"
)

// Platform-tuned posts (owner, 2026-11-30). Every organic post ends with the hashtags its
// platform rewards (posttune). The tags are written once per ad by marketflow-ai's free writer
// (field post_hashtags: brand context, market research, knowledge base, honest angles only) and
// kept on the brief as metadata.hashtags, so every platform and every retry uses the same list.
// Without the writer the business's and the offering's own names are the tags. A teaser clue's
// tags never name the product.

// metaHashtags is the brief metadata key holding the ad's hashtags.
const metaHashtags = "hashtags"

// hashtagTimeout bounds the writer call; the post never waits longer for its tags.
const hashtagTimeout = 12 * time.Second

// Hashtags returns the ad's hashtags, writing and storing them the first time.
func (k *PostKit) Hashtags(ctx context.Context, b *ent.CreativeBrief) []string {
	if b == nil {
		return nil
	}
	if have := posttune.Tags(strs(b.Metadata[metaHashtags])); len(have) > 0 {
		return have
	}
	tags := k.writeHashtags(ctx, b)
	tags = posttune.Tags(append(tags, k.ownTags(ctx, b)...))
	if len(tags) == 0 {
		return nil
	}
	list := make([]any, len(tags))
	for i, t := range tags {
		list[i] = t
	}
	if _, err := k.Svc.UpdateBrief(ctx, b.TenantID, b.ID, BriefInput{Metadata: map[string]any{metaHashtags: list}, mergeMetadata: true}); err != nil {
		k.Svc.logger.Debug("hashtags not kept on the brief", zap.String("brief_id", b.ID.String()), zap.Error(err))
	}
	return tags
}

// ownTags are the business's and the offering's names as tags (the offering is left out of a
// teaser clue).
func (k *PostKit) ownTags(ctx context.Context, b *ent.CreativeBrief) []string {
	var out []string
	if t, err := k.Svc.db.Tenant.Get(ctx, b.TenantID); err == nil {
		out = append(out, posttune.FromWords(t.Name))
	}
	if !SeriesClue(b.Metadata) {
		out = append(out, posttune.FromWords(str(b.Offering["name"])))
	}
	return out
}

// writeHashtags asks marketflow-ai's free writer once; nil when it is unavailable or refuses.
func (k *PostKit) writeHashtags(ctx context.Context, b *ent.CreativeBrief) []string {
	if k.Jobs == nil || k.Jobs.aiBaseURL == "" {
		return nil
	}
	form := map[string]string{"ad_name": b.Title, "goal": b.Objective, "audience": b.Audience}
	if s := SeriesOf(b.Metadata); s != nil && s.Stage == SeriesClueStage {
		form["ad_name"] = "a teaser for a launch that is not named yet"
		form["rule"] = "the product is a secret until the reveal: no tag may name or describe it"
	} else {
		form["offer"] = strings.TrimSpace(str(b.Offering["name"]) + ": " + str(b.Offering["description"]))
	}
	body := map[string]any{"tenant_id": b.TenantID.String(), "field": "post_hashtags", "form": form, "language": b.Language}
	data, status, err := k.Jobs.aiCall(ctx, http.MethodPost, "/api/v1/internal/os/field-suggest", body, hashtagTimeout)
	if err != nil || status != http.StatusOK {
		k.Svc.logger.Debug("hashtags not written", zap.String("brief_id", b.ID.String()), zap.Int("status", status), zap.Error(err))
		return nil
	}
	var out struct {
		Items []string `json:"items"`
	}
	if json.Unmarshal(data, &out) != nil {
		return nil
	}
	return out.Items
}

// tune fits a caption to one platform with the ad's hashtags.
func (k *PostKit) tune(ctx context.Context, b *ent.CreativeBrief, platform, caption string) string {
	if _, ok := posttune.Specs[strings.ToLower(platform)]; !ok {
		return caption
	}
	out := posttune.Tune(platform, caption, k.Hashtags(ctx, b))
	if utf16Len(out) > postcaption.Limit {
		return caption // the words matter more than the tags
	}
	return out
}

func utf16Len(s string) int { return len(utf16.Encode([]rune(s))) }

// playlistName is the name offered for a new YouTube playlist: the offering (the series title
// for a teaser series, so a clue never names the product), else the ad's name.
func playlistName(b *ent.CreativeBrief) string {
	name := strings.TrimSpace(str(b.Offering["name"]))
	if SeriesOf(b.Metadata) != nil {
		name, _, _ = strings.Cut(b.Title, ":")
	}
	if name == "" {
		name = b.Title
	}
	if r := []rune(strings.TrimSpace(name)); len(r) > 150 {
		name = string(r[:150])
	}
	return strings.TrimSpace(name)
}

// seriesWords adds a series part's line to a post: a clue points to the next ad, the reveal
// names the launch date and the waitlist.
func seriesWords(words string, s *SeriesPart) string {
	if s == nil {
		return words
	}
	var add []string
	if s.Stage == SeriesClueStage {
		add = append(add, s.Next)
	} else {
		if s.Launch != "" && !strings.Contains(words, s.Launch) {
			add = append(add, "Launching "+s.Launch)
		}
		if s.Waitlist != "" {
			add = append(add, "Join the waitlist: "+s.Waitlist)
		}
	}
	for _, a := range add {
		if a = strings.TrimSpace(a); a != "" && !strings.Contains(words, a) {
			words = strings.TrimSpace(words + "\n" + a)
		}
	}
	return words
}
