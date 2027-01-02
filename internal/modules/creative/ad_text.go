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
	"github.com/bengobox/marketflow-api/internal/platform/searchthemes"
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
	text, product := k.writeAdText(ctx, v)
	if text == "" {
		// An uploaded video has no words of its own: what the product's own description says is true
		// and better than an empty field. It is not kept, so the next look asks the writer again.
		return firstNonEmpty(words, product)
	}
	if err := addVersionMeta(ctx, k.Svc.db, v.TenantID, v.ID, map[string]any{metaAdText: text}); err != nil {
		k.Svc.logger.Debug("ad text not kept on the version", zap.String("version_id", v.ID.String()), zap.Error(err))
	}
	return text
}

// offeringOf is the name and description of what the brief advertises: its chosen offering, else the
// one catalogue item its title names ("toothgel" finds "Bright Toothgel"). Two that fit are no answer.
func (k *PostKit) offeringOf(ctx context.Context, b *ent.CreativeBrief) (name, description string) {
	name, description = strings.TrimSpace(str(b.Offering["name"])), strings.TrimSpace(str(b.Offering["description"]))
	if name != "" || k.Search == nil || strings.TrimSpace(b.Title) == "" {
		return name, description
	}
	found, err := k.Search(ctx, b.TenantID, b.Title, 5)
	if err != nil {
		return "", ""
	}
	for _, o := range found {
		if !searchthemes.About(b.Title, o.Name, "") {
			continue
		}
		if name != "" {
			return "", ""
		}
		name, description = strings.TrimSpace(o.Name), strings.TrimSpace(o.Description)
	}
	return name, description
}

// writeAdText asks the writer once; text is "" when it is unavailable or refuses. product is the
// name and description of what is sold, "" when one of them is not known.
func (k *PostKit) writeAdText(ctx context.Context, v *ent.CreativeVersion) (text, product string) {
	if k.Jobs == nil || k.Jobs.aiBaseURL == "" {
		return "", ""
	}
	b, err := k.Svc.db.CreativeBrief.Get(ctx, v.BriefID)
	if err != nil {
		return "", ""
	}
	// A brief that names no offering (an uploaded poster) is named by its title.
	name, description := k.offeringOf(ctx, b)
	if name != "" && description != "" {
		product = name + "\n" + description
	}
	offer := strings.Trim(name+": "+description, ": ")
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
		k.Svc.logger.Info("ad text not written", zap.String("version_id", v.ID.String()), zap.Int("status", status), zap.Error(err))
		return "", product
	}
	var out struct {
		Text string `json:"text"`
	}
	if json.Unmarshal(data, &out) != nil {
		return "", product
	}
	return strings.TrimSpace(out.Text), product
}

func endCard(c map[string]any) map[string]any {
	m, _ := c["end_card"].(map[string]any)
	return m
}
