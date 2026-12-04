// Package onboarding guides a new tenant through setting up MarketFlow: a checklist computed
// from data that already exists, and a suggested brand context built from what the business
// already has in other services. It owns no business data: the profile and brand context are
// saved through their own endpoints, and catalogue and identity data stay with their owners
// (inventory-api, pos-api, auth-api, codevertex-website), read here only as snapshots.
package onboarding

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/connectedaccount"
	"github.com/bengobox/marketflow-api/internal/ent/funnel"
	"github.com/bengobox/marketflow-api/internal/ent/lead"
	"github.com/bengobox/marketflow-api/internal/ent/marketflowuser"
	"github.com/bengobox/marketflow-api/internal/ent/testimonial"
	"github.com/bengobox/marketflow-api/internal/modules/brandimages"
	"github.com/bengobox/marketflow-api/internal/modules/creative"
	"github.com/bengobox/marketflow-api/internal/modules/marketingos"
	"github.com/bengobox/marketflow-api/internal/modules/tenant"
	"github.com/bengobox/marketflow-api/internal/modules/tenant/metastore"
	"github.com/bengobox/marketflow-api/internal/platform/shareddefaults"
)

// BrandStore reads the saved brand context (marketingos.Service is the only writer).
type BrandStore interface {
	GetBrandContext(ctx context.Context, tenantID uuid.UUID) (marketingos.BrandContext, error)
}

// Service builds the checklist and the brand context draft.
type Service struct {
	db           *ent.Client
	brand        BrandStore
	auth         *tenant.Syncer
	top          *creative.TopOfferings
	website      *WebsiteCatalog
	platformSlug string
	logger       *zap.Logger
	// minBrandImages completes the brand_images step (brandimages.Config.Min).
	minBrandImages int
	// planStatus reads the subscription status for the plan step (quick_start.go); nil leaves the
	// step to the owner's mark.
	planStatus func(ctx context.Context, tenantID string) (string, bool)
	// seed wires the seed defaults run (seed.go); an empty value runs only the draft parts.
	seed SeedDeps
	// inherited counts shared pictures the business inherits (WithInheritedPictures); nil none.
	inherited func(ctx context.Context, t *ent.Tenant) int
}

// NewService wires the sources; auth, top and website may be nil (that source is skipped).
func NewService(db *ent.Client, brand BrandStore, auth *tenant.Syncer, top *creative.TopOfferings, website *WebsiteCatalog, platformSlug string, logger *zap.Logger) *Service {
	return &Service{db: db, brand: brand, auth: auth, top: top, website: website, platformSlug: platformSlug,
		logger: logger.Named("onboarding"), minBrandImages: brandimages.DefaultConfig().Min}
}

// WithInheritedPictures counts the shared pictures a business inherits without copies (a Forever
// business's featured, pool and official pictures; a business's own pool) toward the brand_images
// step, so it ticks itself when they reach the minimum.
func (s *Service) WithInheritedPictures(f func(ctx context.Context, t *ent.Tenant) int) *Service {
	s.inherited = f
	return s
}

// WithBrandImagesMin sets how many brand images complete the brand_images step.
func (s *Service) WithBrandImagesMin(n int) *Service {
	if n > 0 {
		s.minBrandImages = n
	}
	return s
}

// draftBudget bounds the whole draft; each outside source has its own shorter timeout inside it.
const draftBudget = 4 * time.Second

// Step is one item of the setup checklist.
type Step struct {
	Key      string `json:"key"`
	Done     bool   `json:"done"`
	Optional bool   `json:"optional,omitempty"`
}

// Checklist is the tenant's setup progress. Done and Total count required steps only.
type Checklist struct {
	Steps     []Step `json:"steps"`
	Done      int    `json:"done"`
	Total     int    `json:"total"`
	Complete  bool   `json:"complete"`
	Dismissed bool   `json:"dismissed"`
}

// Checklist computes progress from existing data: each step is one indexed existence check.
func (s *Service) Checklist(ctx context.Context, tenantID uuid.UUID) (Checklist, error) {
	t, err := s.db.Tenant.Get(ctx, tenantID)
	if err != nil {
		return Checklist{}, fmt.Errorf("load tenant: %w", err)
	}
	meta := shareddefaults.Meta(t)
	bc, _ := s.brand.GetBrandContext(ctx, tenantID)

	hasChannel := t.WhatsappNumber != nil && strings.TrimSpace(*t.WhatsappNumber) != ""
	if !hasChannel {
		hasChannel, _ = s.db.ConnectedAccount.Query().
			Where(connectedaccount.TenantID(tenantID), connectedaccount.Status("active")).Exist(ctx)
	}
	hasCapture, _ := s.db.Funnel.Query().Where(funnel.TenantID(tenantID), funnel.Status("published")).Exist(ctx)
	if !hasCapture {
		hasCapture, _ = s.db.Lead.Query().Where(lead.TenantID(tenantID)).Exist(ctx)
	}
	team, _ := s.db.MarketflowUser.Query().Where(marketflowuser.TenantID(tenantID)).Limit(2).Count(ctx)

	planStep, widgetStep, shareStep := s.quickStartSteps(ctx, tenantID, meta, strings.EqualFold(t.BusinessType, tenant.BusinessTypeFLP))
	var steps []Step
	// The plan comes first, as at sign-up: a business starts on its trial and chooses here. A
	// billing-exempt caller (the platform owner, a sub_exempt tenant) has every feature and no
	// trial, so it gets no plan step.
	if !billingExempt(ctx) {
		steps = append(steps, planStep)
	}
	steps = append(steps, []Step{
		// The business address places the ads' scenes in its own town (owner, 2026-11-20); a Forever
		// tenant without one uses the platform default (Forever Living Kenya's office).
		{Key: "profile", Done: str(meta, "tagline") != "" && str(meta, "bio") != "" && (hasChannel || str(meta, "contact_email") != "") &&
			(str(meta, creative.MetaBusinessAddress) != "" || strings.EqualFold(t.BusinessType, tenant.BusinessTypeFLP) || s.authAddress(ctx, t.Slug) != "")},
	}...)
	// No tenant declares products (owner, 2026-11-03). A Forever tenant sells the seeded Forever
	// products, and its one requirement is a distributor ID, so every product links to its own
	// Forever shop. Every other tenant's offerings come from its own catalogue (inventory, POS,
	// the website), so it has no products step at all.
	if strings.EqualFold(t.BusinessType, tenant.BusinessTypeFLP) {
		_, linked := tenant.FLPLinks(t)
		steps = append(steps, Step{Key: "forever_shop", Done: linked})
	}
	steps = append(steps, []Step{
		{Key: "brand_context", Done: strings.TrimSpace(bc.Positioning) != "" && len(bc.Audience) > 0 && len(bc.Offers) > 0},
		// Pictures of the business itself (brandimages), which posters and video ads use next to
		// an offering's own photos.
		{Key: "brand_images", Done: s.brandPictures(ctx, t, meta) >= s.minBrandImages},
		{Key: "channels", Done: hasChannel},
		{Key: "lead_capture", Done: hasCapture},
		// Quick start (Sprint 6): the chat widget on the business's site and the public page shared.
		widgetStep,
		shareStep,
		{Key: "team", Done: team > 1, Optional: true},
	}...)
	out := Checklist{Steps: steps}
	for _, st := range steps {
		if st.Optional {
			continue
		}
		out.Total++
		if st.Done {
			out.Done++
		}
	}
	out.Complete = out.Done == out.Total
	if state, ok := meta[tenant.OnboardingMetadataKey].(map[string]any); ok {
		_, out.Dismissed = state["dismissed_at"].(string)
	}
	return out, nil
}

// brandPictures is the business's own brand photos plus the shared pictures it inherits.
func (s *Service) brandPictures(ctx context.Context, t *ent.Tenant, meta map[string]any) int {
	n := len(brandimages.Keys(meta, t.ID, 0))
	if s.inherited != nil {
		n += s.inherited(ctx, t)
	}
	return n
}

// SetDismissed hides (or brings back) the setup prompt on the dashboard.
func (s *Service) SetDismissed(ctx context.Context, tenantID uuid.UUID, dismissed bool) error {
	state := map[string]any{}
	if dismissed {
		state["dismissed_at"] = time.Now().UTC().Format(time.RFC3339)
	}
	return metastore.SetKeys(ctx, s.db, tenantID, map[string]any{tenant.OnboardingMetadataKey: state})
}

// ProfileDefaults are values for the profile form taken from auth-api, used only where the
// MarketFlow profile has nothing yet.
type ProfileDefaults struct {
	ContactEmail string `json:"contact_email,omitempty"`
	WhatsApp     string `json:"whatsapp_number,omitempty"`
	LogoURL      string `json:"logo_url,omitempty"`
	Website      string `json:"website,omitempty"`
	BrandColor   string `json:"brand_primary_color,omitempty"`
	// BusinessAddress prefills the address: the platform default for a Forever tenant only.
	BusinessAddress string `json:"business_address,omitempty"`
}

// Suggestion is a catalogue entry the owner can add to the public profile's offerings.
type Suggestion struct {
	Name         string  `json:"name"`
	Description  string  `json:"description,omitempty"`
	PriceLabel   string  `json:"price_label,omitempty"`
	ImageURL     string  `json:"image_url,omitempty"`
	URL          string  `json:"url,omitempty"`
	Source       string  `json:"source"` // pos | inventory | website | course
	QuantitySold float64 `json:"quantity_sold,omitempty"`
}

// Draft is a brand context the owner reviews before saving. Suggested keeps every field the
// owner already filled and only fills the empty ones.
type Draft struct {
	Current   marketingos.BrandContext `json:"current"`
	Suggested marketingos.BrandContext `json:"suggested"`
	Offerings []Suggestion             `json:"offerings"` // never null (compose)
	Profile   ProfileDefaults          `json:"profile"`
	Sources   []string                 `json:"sources"`
}

// Draft gathers what the business already has elsewhere. Sources run in parallel inside
// draftBudget; one that fails or times out is left out, never fails the whole draft.
func (s *Service) Draft(ctx context.Context, tenantID uuid.UUID) (Draft, error) {
	t, err := s.db.Tenant.Get(ctx, tenantID)
	if err != nil {
		return Draft{}, fmt.Errorf("load tenant: %w", err)
	}
	current, err := s.brand.GetBrandContext(ctx, tenantID)
	if err != nil {
		return Draft{}, err
	}
	testimonials, _ := s.db.Testimonial.Query().
		Where(testimonial.TenantIDEQ(tenantID), testimonial.IsPublishedEQ(true)).
		Order(ent.Desc(testimonial.FieldRating), ent.Asc(testimonial.FieldDisplayOrder)).
		Limit(5).All(ctx)

	ctx, cancel := context.WithTimeout(ctx, draftBudget)
	defer cancel()
	var (
		wg      sync.WaitGroup
		auth    *tenant.AuthProfile
		top     []creative.TopOffering
		catalog Catalog
		webOK   bool
	)
	if s.auth != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if p, err := s.auth.AuthProfile(ctx, t.Slug); err == nil {
				auth = p
			}
		}()
	}
	isPlatform := s.platformSlug != "" && t.Slug == s.platformSlug
	if isPlatform && s.website != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if c, err := s.website.Load(ctx); err == nil {
				catalog, webOK = c, true
			}
		}()
	}
	if !isPlatform && s.top != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if items, err := s.top.Top(ctx, tenantID, 20); err == nil {
				top = items
			}
		}()
	}
	wg.Wait()

	d := compose(composeInput{
		tenant: t, current: current, auth: auth, top: top,
		catalog: catalog, website: webOK, testimonials: testimonials,
	})
	if auth != nil && auth.Address != "" {
		// The head office address the account (auth-api) holds, which the ads use first.
		d.Profile.BusinessAddress = auth.Address
	} else if str(t.Metadata, creative.MetaBusinessAddress) == "" && strings.EqualFold(t.BusinessType, tenant.BusinessTypeFLP) {
		d.Profile.BusinessAddress = creative.FLPDefaultAddress(ctx, s.db, tenantID)
	}
	return d, nil
}

func str(meta map[string]any, key string) string {
	s, _ := meta[key].(string)
	return strings.TrimSpace(s)
}

// authAddress is the head office address auth-api holds for the tenant ("" when none or unread).
func (s *Service) authAddress(ctx context.Context, slug string) string {
	if s.auth == nil {
		return ""
	}
	p, err := s.auth.AuthProfile(ctx, slug)
	if err != nil || p == nil {
		return ""
	}
	return strings.TrimSpace(p.Address)
}
