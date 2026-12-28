package creative

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/platform/postcaption"
)

// The text of a Meta ad (owner, 2026-12-07): the Boost box held only a poster's headline and
// subline ("Digitika Kids & Teens / Tech Explorers"). An ad that has its own caption keeps it;
// otherwise marketflow-ai's free writer drafts it once (field meta_primary_text: hook in the first
// 125 characters, the true facts, one next step) and the version keeps it, so every later Boost
// and retry shows the same words. Without the writer the ad's own words stand.

// metaAdText is the version metadata key of the drafted ad text.
const metaAdText = "meta_ad_text"

// adTextTimeout bounds the writer call; the Boost dialog never waits longer.
const adTextTimeout = 12 * time.Second

// AdText is a Meta ad's primary text for a version.
func (k *PostKit) AdText(ctx context.Context, v *ent.CreativeVersion) string {
	if v == nil {
		return ""
	}
	for _, key := range []string{"caption", "primary_text", "body"} {
		if s := strings.TrimSpace(str(v.Copy[key])); s != "" {
			return s
		}
	}
	if s := strings.TrimSpace(str(v.Metadata[metaAdText])); s != "" {
		return s
	}
	words := postcaption.Words(v.Copy)
	text := k.writeAdText(ctx, v)
	if text == "" {
		return words
	}
	if err := addVersionMeta(ctx, k.Svc.db, v.TenantID, v.ID, map[string]any{metaAdText: text}); err != nil {
		k.Svc.logger.Debug("ad text not kept on the version", zap.String("version_id", v.ID.String()), zap.Error(err))
	}
	return text
}

// writeAdText asks the writer once; "" when it is unavailable or refuses.
func (k *PostKit) writeAdText(ctx context.Context, v *ent.CreativeVersion) string {
	if k.Jobs == nil || k.Jobs.aiBaseURL == "" {
		return ""
	}
	b, err := k.Svc.db.CreativeBrief.Get(ctx, v.BriefID)
	if err != nil {
		return ""
	}
	// A brief without a chosen offering (an uploaded poster) is named by its title.
	offer := strings.Trim(strings.TrimSpace(str(b.Offering["name"]))+": "+strings.TrimSpace(str(b.Offering["description"])), ": ")
	form := map[string]string{
		"ad_name":  b.Title,
		"offer":    firstNonEmpty(offer, b.Title),
		"goal":     b.Objective,
		"audience": b.Audience,
		"cta":      firstNonEmpty(str(v.Copy["cta"]), str(endCard(v.Copy)["cta"])),
		"ad_words": postcaption.Words(v.Copy),
	}
	body := map[string]any{"tenant_id": v.TenantID.String(), "field": "meta_primary_text", "form": form, "language": b.Language}
	data, status, err := k.Jobs.aiCall(ctx, http.MethodPost, "/api/v1/internal/os/field-suggest", body, adTextTimeout)
	if err != nil || status != http.StatusOK {
		k.Svc.logger.Debug("ad text not written", zap.String("version_id", v.ID.String()), zap.Int("status", status), zap.Error(err))
		return ""
	}
	var out struct {
		Text string `json:"text"`
	}
	if json.Unmarshal(data, &out) != nil {
		return ""
	}
	return strings.TrimSpace(out.Text)
}

func endCard(c map[string]any) map[string]any {
	m, _ := c["end_card"].(map[string]any)
	return m
}
