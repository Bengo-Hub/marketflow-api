package worker

import (
	"context"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	entsql "entgo.io/ent/dialect/sql"
	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/activity"
	"github.com/bengobox/marketflow-api/internal/ent/campaign"
	"github.com/bengobox/marketflow-api/internal/modules/marketingos"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
)

// Vera's campaign-aware sales replies (owner brief, 9 December 2026). A lead from the kids'
// courses ad was answered with adult CCNA prices: the assistant never knew which ad the lead
// answered. Each lead reply now carries the campaign, the reply's place under the cap and the
// links already sent, and the closing reply ends with the business's own contact block.

// Inherited settings (platform row, a tenant row only when the business customises it).
const (
	keySalesReplyCap    = "sales.reply_cap"
	keySalesPhone       = "sales.support_phone"
	keySalesEmail       = "sales.support_email"
	keySalesMapsURL     = "sales.maps_url"
	keySalesDirections  = "sales.directions"
	maxSalesReplyCapSet = 10
)

// salesReplyCap is how many times the assistant answers a lead before the team takes over:
// sales.reply_cap (1 to 10), else leadReplyCap.
func salesReplyCap(ctx context.Context, db *ent.Client, tenantID uuid.UUID) int {
	if db == nil {
		return leadReplyCap
	}
	n, err := strconv.Atoi(strings.TrimSpace(svcconfig.Value(ctx, db, tenantID, keySalesReplyCap)))
	if err != nil || n < 1 || n > maxSalesReplyCapSet {
		return leadReplyCap
	}
	return n
}

// leadCampaign is the campaign a lead came from: the lead's own campaign, else the boost whose
// instant form the lead filled (lead metadata meta_form_id, launch state meta_lead_form_id).
func leadCampaign(ctx context.Context, db *ent.Client, ld *ent.Lead) *ent.Campaign {
	if ld == nil || db == nil {
		return nil
	}
	if ld.CampaignID != nil {
		if c, err := db.Campaign.Query().Where(campaign.ID(*ld.CampaignID), campaign.TenantID(ld.TenantID)).Only(ctx); err == nil {
			return c
		}
	}
	form, _ := ld.Metadata["meta_form_id"].(string)
	if strings.TrimSpace(form) == "" {
		return nil
	}
	c, err := db.Campaign.Query().Where(campaign.TenantID(ld.TenantID), func(s *entsql.Selector) {
		s.Where(entsql.P(func(b *entsql.Builder) {
			b.WriteString(s.C(campaign.FieldMetadata) + "->'launch'->'state'->>'meta_lead_form_id' = ")
			b.Arg(form)
		}))
	}).First(ctx)
	if err != nil {
		return nil
	}
	return c
}

// campaignPlan is the boost's launch plan (its ad text, link and objective).
func campaignPlan(c *ent.Campaign) map[string]any {
	if c == nil {
		return nil
	}
	launch, _ := c.Metadata["launch"].(map[string]any)
	plan, _ := launch["plan"].(map[string]any)
	return plan
}

// planLink is the plan's landing page, "" unless it is an https address.
func planLink(plan map[string]any) string {
	link, _ := plan["link"].(string)
	link = strings.TrimSpace(link)
	if !strings.HasPrefix(link, "https://") {
		return ""
	}
	return link
}

var urlInText = regexp.MustCompile(`https?://[^\s<>"')\]]+`)

// sentLinks are the links the business already sent the lead on any channel (newest 50
// messages), so the assistant never sends one twice.
func sentLinks(ctx context.Context, db *ent.Client, l *ent.Lead) []string {
	acts, err := db.Activity.Query().Where(
		activity.TenantID(l.TenantID), activity.EntityType("lead"), activity.EntityID(l.ID), activity.Direction("outbound"),
	).Order(ent.Desc(activity.FieldPerformedAt)).Limit(50).All(ctx)
	if err != nil {
		return nil
	}
	seen := map[string]bool{}
	var out []string
	for _, a := range acts {
		if a.Body == nil {
			continue
		}
		for _, u := range urlInText.FindAllString(*a.Body, -1) {
			u = strings.TrimRight(u, ".,;:!?")
			if !seen[u] && len(out) < 20 {
				seen[u] = true
				out = append(out, u)
			}
		}
	}
	return out
}

// leadSource says, in words, how the lead reached the business.
func leadSource(l *ent.Lead) string {
	if _, ok := l.Metadata["meta_form_id"].(string); ok {
		return "a Facebook or Instagram lead form on the business's ad"
	}
	switch s := strings.ToLower(l.Source); {
	case s == "":
		return ""
	case strings.Contains(s, "website") || strings.Contains(s, "form"):
		return "a form on the business's website"
	case strings.Contains(s, "whatsapp"):
		return "WhatsApp"
	default:
		return strings.ReplaceAll(s, "_", " ")
	}
}

// leadSalesPayload is the sales context sent with a lead reply (marketflow-ai leadReplyRequest).
func leadSalesPayload(ctx context.Context, db *ent.Client, l *ent.Lead, channel string, reply, capN int, closing bool) map[string]any {
	name := ""
	if l.FirstName != nil {
		name = strings.TrimSpace(*l.FirstName)
	}
	out := map[string]any{
		"lead_name": name, "channel": channel, "source": leadSource(l),
		"reply_number": reply, "reply_cap": capN, "closing": closing,
		"sent_links": sentLinks(ctx, db, l),
	}
	if c := leadCampaign(ctx, db, l); c != nil {
		plan := campaignPlan(c)
		adText, _ := plan["message"].(string)
		out["campaign"] = map[string]any{"name": c.Name, "ad_text": strings.TrimSpace(adText), "link": planLink(plan)}
	}
	return out
}

// closeInfo is what the closing reply adds after the assistant's text.
type closeInfo struct {
	OfferLink, Phone, Email, MapsURL, Directions string
	// Sent are links already sent: never added again.
	Sent []string
}

// businessFactsFor reads the business's own facts (marketingos.Service.BusinessFacts): auth-api's
// tenant profile (phone, email, head office address), then the website. Set once by
// SetBusinessFacts; nil leaves the close block to the sales.* settings and the tenant row.
var businessFactsFor func(ctx context.Context, tenantID uuid.UUID) (marketingos.BusinessFacts, error)

// SetBusinessFacts wires the business facts the closing lead reply reads.
func SetBusinessFacts(f func(ctx context.Context, tenantID uuid.UUID) (marketingos.BusinessFacts, error)) {
	businessFactsFor = f
}

// leadCloseInfo reads the business's sales contacts: its own sales.* settings (never a platform
// row: one business's phone must never reach another's leads), else its facts from auth-api and
// its website (nothing is copied: a change in SSO shows in the next closing reply).
func leadCloseInfo(ctx context.Context, db *ent.Client, l *ent.Lead) closeInfo {
	ci := closeInfo{
		Phone:      svcconfig.TenantValue(ctx, db, l.TenantID, keySalesPhone),
		Email:      svcconfig.TenantValue(ctx, db, l.TenantID, keySalesEmail),
		MapsURL:    svcconfig.TenantValue(ctx, db, l.TenantID, keySalesMapsURL),
		Directions: svcconfig.TenantValue(ctx, db, l.TenantID, keySalesDirections),
		Sent:       sentLinks(ctx, db, l),
	}
	ci.OfferLink = planLink(campaignPlan(leadCampaign(ctx, db, l)))
	if businessFactsFor != nil && (ci.Phone == "" || ci.Email == "" || ci.Directions == "") {
		if f, err := businessFactsFor(ctx, l.TenantID); err == nil {
			fillCloseFromFacts(&ci, f)
		}
	}
	return ci
}

// fillCloseFromFacts fills what the sales.* settings left empty from the business's facts; the
// map link is a search for the address when the business set none.
func fillCloseFromFacts(ci *closeInfo, f marketingos.BusinessFacts) {
	if ci.Phone == "" {
		ci.Phone = strings.TrimSpace(f.Phone)
	}
	if ci.Email == "" {
		ci.Email = strings.TrimSpace(f.SalesEmail)
	}
	if ci.Email == "" {
		ci.Email = strings.TrimSpace(f.Email)
	}
	if ci.Directions == "" {
		ci.Directions = strings.TrimSpace(f.Address)
	}
	if ci.MapsURL == "" && strings.TrimSpace(f.Address) != "" {
		ci.MapsURL = "https://www.google.com/maps/search/?api=1&query=" + url.QueryEscape(strings.TrimSpace(f.Address))
	}
}
