package worker

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	entsql "entgo.io/ent/dialect/sql"
	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/campaign"
	"github.com/bengobox/marketflow-api/internal/ent/tenant"
	"github.com/bengobox/marketflow-api/internal/modules/marketingos"
	tenantmod "github.com/bengobox/marketflow-api/internal/modules/tenant"
	"github.com/bengobox/marketflow-api/internal/platform/shareddefaults"
	"github.com/google/uuid"
)

// splitName is unused now that Lead has first_name/last_name natively; kept
// for reference in case future lead sources supply only a full name string.
var _ = splitName

// templatePlaceholder matches {{var_name}} with optional whitespace and
// dot-separated nested paths (e.g. {{ metadata.city }}).
var templatePlaceholder = regexp.MustCompile(`\{\{\s*([a-zA-Z0-9_.]+)\s*\}\}`)

// emailBrandKeys are the variables only the email layout reads.
var emailBrandKeys = []string{"brand_note", "brand_logo_url", "brand_primary_color"}

// hexColorRe is a #rgb or #rrggbb colour, the only form passed to the email layout's styles.
var hexColorRe = regexp.MustCompile(`^#(?:[0-9a-fA-F]{3}|[0-9a-fA-F]{6})$`)

// resolveNurtureVariables returns the full variable map that a nurture step
// should ship to notifications-api. It augments the step's own `variables`
// map (static copy) with dynamic per-lead / per-tenant attributes so
// templates like "Hi {{first_name}}" and "Order here: {{product_link}}"
// actually render the recipient's name and the FBO's distribID-embedded
// shop link — not literal curly braces.
//
// Keys live in a flat namespace so the same substitution works whether the
// downstream renderer is notifications-api (which supports templating) or a
// bare fallback — we also return a rendered `body`/`subject` pair below.
func resolveNurtureVariables(
	ctx context.Context,
	db *ent.Client,
	stepVars map[string]any,
	ld *ent.Lead,
	tenantID uuid.UUID,
) map[string]any {
	vars := map[string]any{}
	for k, v := range stepVars {
		vars[k] = v
	}

	if ld != nil {
		first := ""
		last := ""
		if ld.FirstName != nil {
			first = strings.TrimSpace(*ld.FirstName)
		}
		if ld.LastName != nil {
			last = strings.TrimSpace(*ld.LastName)
		}
		full := strings.TrimSpace(first + " " + last)
		putIfEmpty(vars, "first_name", first)
		putIfEmpty(vars, "last_name", last)
		putIfEmpty(vars, "full_name", full)
		putIfEmpty(vars, "lead_id", ld.ID.String())
		if ld.Email != nil {
			putIfEmpty(vars, "email", *ld.Email)
		}
		if ld.Phone != nil {
			putIfEmpty(vars, "phone", *ld.Phone)
		}
		if ld.LeadType != "" {
			putIfEmpty(vars, "lead_type", ld.LeadType)
		}
		// A lead without a name is greeted "Hi there", never with a raw {{first_name}}.
		putIfEmpty(vars, "first_name", "there")
	}

	// Per-tenant FLP + branding vars. These only need resolving when the
	// step actually references them; cheap enough to always fetch.
	tn, err := db.Tenant.Query().Where(tenant.IDEQ(tenantID)).Only(ctx)
	if err == nil {
		putIfEmpty(vars, "fbo_name", tn.Name)
		putIfEmpty(vars, "tenant_slug", tn.Slug)
		// Email branding (Sprint 7 #48). notifications-api's shared layout already prints the
		// logo, brand colour, name, email and phone from auth-api; the business's own closing line
		// goes under them as brand_note. The profile logo and colour only fill in where auth-api
		// has none (its values win in the layout).
		putIfEmpty(vars, "brand_note", tenantmod.EmailFooter(tn.Metadata))
		if l := shareddefaults.Str(tn, "logo_url"); strings.HasPrefix(l, "https://") {
			putIfEmpty(vars, "brand_logo_url", l)
		}
		if c := shareddefaults.Str(tn, "brand_primary_color"); hexColorRe.MatchString(c) {
			putIfEmpty(vars, "brand_primary_color", c)
		}
		// Every tenant can be booked at /book/{slug}, the standalone booking page (Sprint 23's
		// instant follow-up links its booking button here).
		booking := "https://marketflow.codevertexafrica.com/book/" + tn.Slug
		putIfEmpty(vars, "booking_link", booking)
		// The public link (marketingos.ReplyLink, owner 2026-12-08): an FBO's /p/{distributor id},
		// else the website, else the storefront of a business that sells, else the booking page.
		// It used to send every non-FBO tenant to an ordering page it may not have.
		link := ""
		// A lead from a boost gets the page that boost advertised (owner, 2026-12-08: a parent who
		// signed up from the kids' coding ad gets the kids' courses, not the home page). It is the
		// campaign's own landing page, so it matches its product, service or category for any
		// business; {{offer_link}} always holds it.
		if offer := campaignOfferLink(ctx, db, ld); offer != "" {
			putIfEmpty(vars, "offer_link", offer)
			link = offer
		}
		if link == "" && replyLinkFor != nil {
			link, _ = replyLinkFor(ctx, tenantID)
		} else if link == "" && strings.EqualFold(tn.BusinessType, tenantmod.BusinessTypeFLP) {
			link = "https://marketflow.codevertexafrica.com/p/" + tn.Slug
		}
		if link == "" {
			link = booking
		}
		putIfEmpty(vars, "profile_link", link)
		// "Share your experience": the tenant's public testimonial link (/t/{slug}); what a
		// customer sends there waits for the tenant's review (owner, 2026-11-24).
		putIfEmpty(vars, "testimonial_link", "https://marketflow.codevertexafrica.com/t/"+tn.Slug)
		if tn.WhatsappNumber != nil && *tn.WhatsappNumber != "" {
			waNumber := onlyDigits(*tn.WhatsappNumber)
			putIfEmpty(vars, "whatsapp_number", waNumber)
			putIfEmpty(vars, "whatsapp_link", buildWhatsAppLink(waNumber, tn.Name))
		}
		if b, ok := tenantmod.FLPLinks(tn); ok {
			putIfEmpty(vars, "product_link", b.ShopURL())
			putIfEmpty(vars, "shop_link", b.ShopURL())
			putIfEmpty(vars, "recruit_link", b.RecruitURL())
			putIfEmpty(vars, "join_link", b.RecruitURL())
		}
	}

	return vars
}

// renderTemplate replaces {{var}} placeholders in s with values from vars.
// Missing placeholders are left intact (visible in the final message) so we
// never swallow a configuration mistake silently.
func renderTemplate(s string, vars map[string]any) string {
	if s == "" || vars == nil {
		return s
	}
	return templatePlaceholder.ReplaceAllStringFunc(s, func(match string) string {
		m := templatePlaceholder.FindStringSubmatch(match)
		if len(m) < 2 {
			return match
		}
		if v, ok := lookupPath(vars, m[1]); ok {
			return fmt.Sprintf("%v", v)
		}
		return match
	})
}

func lookupPath(m map[string]any, path string) (any, bool) {
	parts := strings.Split(path, ".")
	var cur any = m
	for _, p := range parts {
		asMap, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		v, ok := asMap[p]
		if !ok {
			return nil, false
		}
		cur = v
	}
	return cur, true
}

func putIfEmpty(m map[string]any, k, v string) {
	if v == "" {
		return
	}
	if existing, ok := m[k]; !ok || existing == "" || existing == nil {
		m[k] = v
	}
}

func splitName(full string) (first, last string) {
	trimmed := strings.TrimSpace(full)
	if trimmed == "" {
		return "", ""
	}
	parts := strings.Fields(trimmed)
	if len(parts) == 1 {
		return parts[0], ""
	}
	return parts[0], strings.Join(parts[1:], " ")
}

func onlyDigits(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r >= '0' && r <= '9' {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func buildWhatsAppLink(number, fboName string) string {
	msg := "Hi"
	if fboName != "" {
		msg += " " + fboName
	}
	msg += ", I'm interested in learning more."
	return fmt.Sprintf("https://wa.me/%s?text=%s", number, urlEncode(msg))
}

func urlEncode(s string) string {
	// Minimal encoder sufficient for our canned greeting — keeps the
	// helper local and avoids pulling net/url just for two chars.
	repl := map[string]string{
		" ":  "%20",
		",":  "%2C",
		"'":  "%27",
		"\"": "%22",
		"\n": "%0A",
	}
	out := s
	for k, v := range repl {
		out = strings.ReplaceAll(out, k, v)
	}
	return out
}

// replyLinkFor resolves {{profile_link}} (marketingos.Service.ReplyLink); set once at start by
// SetReplyLink. Nil keeps the FBO page for FBO tenants and the booking page for everyone else.
var replyLinkFor func(ctx context.Context, tenantID uuid.UUID) (string, string)

// SetReplyLink wires the {{profile_link}} resolver; portalBase is MarketFlow's public address.
func SetReplyLink(svc *marketingos.Service, portalBase string) {
	replyLinkFor = func(ctx context.Context, tenantID uuid.UUID) (string, string) {
		return svc.ReplyLink(ctx, tenantID, portalBase)
	}
}

// campaignOfferLink is the landing page of the boost a lead came from: the boost whose instant
// form the lead filled (lead metadata meta_form_id, the boost's launch state meta_lead_form_id),
// with its plan link. "" when the lead did not come from a boost or the boost had no link.
func campaignOfferLink(ctx context.Context, db *ent.Client, ld *ent.Lead) string {
	if ld == nil || db == nil {
		return ""
	}
	form, _ := ld.Metadata["meta_form_id"].(string)
	if strings.TrimSpace(form) == "" {
		return ""
	}
	c, err := db.Campaign.Query().Where(campaign.TenantID(ld.TenantID), func(s *entsql.Selector) {
		s.Where(entsql.P(func(b *entsql.Builder) {
			b.WriteString(s.C(campaign.FieldMetadata) + "->'launch'->'state'->>'meta_lead_form_id' = ")
			b.Arg(form)
		}))
	}).First(ctx)
	if err != nil {
		return ""
	}
	launch, _ := c.Metadata["launch"].(map[string]any)
	plan, _ := launch["plan"].(map[string]any)
	link, _ := plan["link"].(string)
	link = strings.TrimSpace(link)
	if !strings.HasPrefix(link, "https://") {
		return ""
	}
	return link
}
