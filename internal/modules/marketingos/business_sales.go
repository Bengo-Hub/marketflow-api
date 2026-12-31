package marketingos

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/flp"
	"github.com/bengobox/marketflow-api/internal/flp/shop"
	"github.com/bengobox/marketflow-api/internal/platform/actionlink"
	"github.com/bengobox/marketflow-api/internal/platform/salesplay"
	"github.com/bengobox/marketflow-api/internal/platform/shareddefaults"
)

// What the assistant closes a conversation with (owner, 2026-12-31): how the business delivers and
// what it costs, today's prices, published proof, the video and the next step it offers. On that
// day the visitors of a Forever page were told "I don't have that detail" about delivery to Kisumu
// and about a price that stands in the public shop.

// FactArea is a delivery area of the business with its fee, read from logistics-api, which owns
// areas and fees. Nothing of it is stored here.
type FactArea struct {
	Name string `json:"name"`
	// Fee is the label a customer reads: "free" or "KES 150".
	Fee     string   `json:"fee"`
	Aliases []string `json:"aliases,omitempty"`
}

// AreaReader reads a business's delivery areas by its slug.
type AreaReader func(ctx context.Context, slug string) ([]FactArea, error)

// WithDeliveryAreas lets BusinessFacts tell the business's own delivery areas; nil leaves them out.
func (s *Service) WithDeliveryAreas(r AreaReader) *Service {
	s.areas = r
	return s
}

// WithPrivacy sets how a business's privacy link is found (creative.TenantPrivacyURL).
func (s *Service) WithPrivacy(f func(*ent.Tenant) string) *Service {
	s.privacy = f
	return s
}

// maxFactShopItems bounds the price list of a store; marketflow-ai puts only the products a
// question is about into a prompt.
const maxFactShopItems = 150

// addSales fills in the sales play, the video, the prices and the delivery areas. Whatever cannot
// be read is left out.
func (s *Service) addSales(ctx context.Context, out *BusinessFacts, t *ent.Tenant) {
	play := salesplay.Load(ctx, s.db, t.ID, t.BusinessType)
	out.Sales = &play
	out.VideoURL = actionlink.Web(metaText(shareddefaults.Meta(t), "video_url", 500))
	if s.privacy != nil {
		out.PrivacyURL = s.privacy(t)
	}
	if !shareddefaults.IsFLP(t) {
		if s.areas != nil {
			actx, cancel := context.WithTimeout(ctx, 3*time.Second)
			out.DeliveryAreas, _ = s.areas(actx, t.Slug)
			cancel()
		}
		return
	}
	b, ok := flp.ForTenant(t.Slug, optional(t.FboDistribID), optional(t.FlpStoreCode), optional(t.FlpLanguage), optional(t.Country))
	if !ok {
		return
	}
	s.addShopPrices(out, t, b, shop.Load(ctx, s.db, b.StoreCode))
}

// addShopPrices puts the store's prices on the featured products that show none, and lists the rest
// of the store with its order links.
func (s *Service) addShopPrices(out *BusinessFacts, t *ent.Tenant, b flp.LinkBuilder, prices map[string]shop.Item) {
	if len(prices) == 0 {
		return
	}
	codes := make([]string, 0, len(prices))
	for c := range prices {
		codes = append(codes, c)
	}
	sort.Strings(codes)
	for _, c := range codes {
		if len(out.ShopItems) == maxFactShopItems {
			break
		}
		it := prices[c]
		out.ShopItems = append(out.ShopItems, FactOffering{Name: it.Name, Price: it.Label(), Link: b.ProductURL(c), OutOfStock: it.OutOfStock})
	}
	list, _ := shareddefaults.Meta(t)["offerings"].([]any)
	byName := map[string]shop.Item{}
	for _, raw := range list {
		m, _ := raw.(map[string]any)
		if it, ok := prices[metaText(m, "flp_item_code", 20)]; ok {
			byName[metaText(m, "name", 100)] = it
		}
	}
	for i, o := range out.Offerings {
		it, ok := byName[o.Name]
		if !ok {
			continue
		}
		if o.Price == "" {
			out.Offerings[i].Price = it.Label()
		}
		out.Offerings[i].OutOfStock = it.OutOfStock
	}
	out.Sources = append(out.Sources, "forever_shop")
}

const maxFactAreas = 60

// NewAreaReader reads GET /api/v1/{slug}/zones/coverage, logistics-api's public answer to "do you
// deliver here". A business without areas gives an empty list. Nil when no address is configured.
func NewAreaReader(baseURL string) AreaReader {
	base := strings.TrimSuffix(strings.TrimSpace(baseURL), "/")
	if base == "" {
		return nil
	}
	hc := &http.Client{Timeout: 5 * time.Second}
	return func(ctx context.Context, slug string) ([]FactArea, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/api/v1/"+url.PathEscape(slug)+"/zones/coverage", nil)
		if err != nil {
			return nil, err
		}
		resp, err := hc.Do(req)
		if err != nil {
			return nil, fmt.Errorf("delivery areas: %w", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode == http.StatusNotFound {
			return nil, nil // not a delivering business
		}
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("delivery areas: status %d", resp.StatusCode)
		}
		var in struct {
			Currency string `json:"currency"`
			Zones    []struct {
				Name    string   `json:"name"`
				Type    string   `json:"zone_type"`
				Fee     float64  `json:"fee"`
				Free    bool     `json:"free"`
				Aliases []string `json:"aliases"`
			} `json:"zones"`
		}
		if err := json.NewDecoder(io.LimitReader(resp.Body, 2<<20)).Decode(&in); err != nil {
			return nil, fmt.Errorf("delivery areas: %w", err)
		}
		var out []FactArea
		for _, z := range in.Zones {
			if len(out) == maxFactAreas {
				break
			}
			if z.Name == "" || (z.Type != "" && z.Type != "delivery") {
				continue
			}
			fee := "free"
			if !z.Free && z.Fee > 0 {
				fee = strings.TrimSpace(in.Currency + " " + strconv.FormatFloat(z.Fee, 'f', -1, 64))
			}
			out = append(out, FactArea{Name: z.Name, Fee: fee, Aliases: z.Aliases})
		}
		return out, nil
	}
}

// salesSettings is the part of the play a business sees and changes in Settings: what holds now,
// and what it would inherit.
func (s *Service) salesSettings(ctx context.Context, tenantID uuid.UUID, businessType string) (now, inherited salesplay.Own) {
	own := func(p salesplay.Play) salesplay.Own {
		c, pr := p.Couriers, p.Proof
		if c == nil {
			c = []salesplay.Courier{}
		}
		if pr == nil {
			pr = []salesplay.Proof{}
		}
		return salesplay.Own{Delivery: &p.Delivery, Couriers: &c, Proof: &pr}
	}
	return own(salesplay.Load(ctx, s.db, tenantID, businessType)), own(salesplay.Load(ctx, s.db, uuid.Nil, businessType))
}
