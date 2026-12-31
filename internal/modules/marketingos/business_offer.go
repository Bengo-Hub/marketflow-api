package marketingos

import (
	"strings"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/flp"
	"github.com/bengobox/marketflow-api/internal/platform/actionlink"
	"github.com/bengobox/marketflow-api/internal/platform/shareddefaults"
)

// What the chat assistant can show a visitor and where it can send them. On 28 and 29 December 2026
// the visitors of a Forever page asked "What products do you offer?" and got a general answer: the
// ten featured products on that very page, their shop links and the booking page never reached the
// assistant.

// FactOffering is one thing the business sells, as its public page shows it.
type FactOffering struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	// Price is the label the business typed ("KES 850"); empty when it shows none.
	Price string `json:"price,omitempty"`
	// Link is the item's own page: the one typed on it, else the distributor's Forever shop page.
	Link string `json:"link,omitempty"`
	// OutOfStock is the Forever shop's own word today; the business can still order it for someone.
	OutOfStock bool `json:"out_of_stock,omitempty"`
}

// maxFactOfferings bounds the list in a chat prompt.
const maxFactOfferings = 12

// WithPortal sets the portal address the business's MarketFlow pages live on; empty leaves the page
// and booking links out of the facts.
func (s *Service) WithPortal(base string) *Service {
	s.portal = strings.TrimSpace(base)
	return s
}

// addOffer fills in the offerings, the business's own pages and, for a Forever distributor, the
// shop and join links that carry its distributor number.
func (s *Service) addOffer(out *BusinessFacts, t *ent.Tenant) {
	out.PageURL = actionlink.ProfileURL(s.portal, t)
	out.BookingURL = actionlink.BookingURL(s.portal, t)
	forever, isForever := flp.LinkBuilder{}, false
	if shareddefaults.IsFLP(t) {
		forever, isForever = flp.ForTenant(t.Slug, optional(t.FboDistribID), optional(t.FlpStoreCode), optional(t.FlpLanguage), optional(t.Country))
	}
	if isForever {
		out.ShopURL, out.JoinURL = forever.ShopURL(), forever.RecruitURL()
	}
	list, _ := shareddefaults.Meta(t)["offerings"].([]any)
	for _, raw := range list {
		if len(out.Offerings) == maxFactOfferings {
			break
		}
		m, _ := raw.(map[string]any)
		o := FactOffering{Name: metaText(m, "name", 100), Description: metaText(m, "description", 200), Price: metaText(m, "price_label", 60)}
		if o.Name == "" {
			continue
		}
		o.Link = actionlink.Web(metaText(m, "url", 500))
		if code := metaText(m, "flp_item_code", 20); o.Link == "" && isForever && code != "" {
			o.Link = forever.ProductURL(code)
		}
		out.Offerings = append(out.Offerings, o)
	}
}

func optional(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}
