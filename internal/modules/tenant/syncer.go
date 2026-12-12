package tenant

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/contact"
	enttenant "github.com/bengobox/marketflow-api/internal/ent/tenant"
	"github.com/bengobox/marketflow-api/internal/flp"
	"github.com/bengobox/marketflow-api/internal/modules/contacts"
	"github.com/bengobox/marketflow-api/internal/modules/marketingos"
	"github.com/google/uuid"
	"go.uber.org/zap"
)

// Syncer handles JIT syncing of tenant data from auth-api.
// On first encounter of a tenant slug (from JWT), it fetches the canonical
// tenant record from auth-api and upserts locally using the SAME UUID so
// all services share a consistent tenant identifier.
type Syncer struct {
	client             *ent.Client
	authAPIURL         string
	platformTenantSlug string
	httpClient         *http.Client
	logger             *zap.Logger
	// profiles caches AuthProfile per slug for authProfileTTL. auth-api stays the owner; this is
	// a short reuse so prefilling forms does not call it on every page load.
	profiles sync.Map // slug -> cachedProfile
	// rechecked is when a tenant that is not active here was last checked with auth-api.
	rechecked sync.Map // slug -> time.Time
}

// recheckEvery bounds how often a non-active tenant is read again from auth-api.
const recheckEvery = time.Minute

type cachedProfile struct {
	p  *AuthProfile
	at time.Time
}

const authProfileTTL = 10 * time.Minute

// NewSyncer creates a new TenantSyncer.
func NewSyncer(client *ent.Client, logger *zap.Logger) *Syncer {
	authAPIURL := os.Getenv("AUTH_API_URL")
	if authAPIURL == "" {
		authAPIURL = "https://sso.codevertexafrica.com"
	}
	platformSlug := os.Getenv("PLATFORM_TENANT")
	if platformSlug == "" {
		platformSlug = "codevertex"
	}
	return &Syncer{
		client:             client,
		authAPIURL:         authAPIURL,
		platformTenantSlug: platformSlug,
		httpClient:         &http.Client{Timeout: 10 * time.Second},
		logger:             logger.Named("tenant.syncer"),
	}
}

// authTenant is the shape returned by auth-api /api/v1/tenants/by-slug/{slug}.
type authTenant struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Slug    string `json:"slug"`
	Status  string `json:"status"`
	Country string `json:"country"`
	LogoURL string `json:"logo_url"`
	Website string `json:"website"`
	// StorefrontDomain is the tenant's active ordering storefront domain (auth-api a9bf733).
	StorefrontDomain string         `json:"storefront_domain"`
	ContactEmail     string         `json:"contact_email"`
	ContactPhone     string         `json:"contact_phone"`
	UseCase          string         `json:"use_case"`
	UseCases         []string       `json:"use_cases"`
	OrgSize          string         `json:"org_size"`
	BrandColors      map[string]any `json:"brand_colors"`
	Metadata         map[string]any `json:"metadata"`
	// Auth-api may include the owner user's profile in the response.
	Owner *struct {
		FirstName string `json:"first_name"`
		LastName  string `json:"last_name"`
		Email     string `json:"email"`
		Phone     string `json:"phone"`
	} `json:"owner,omitempty"`
}

// SyncTenant fetches the tenant from auth-api (by slug) and upserts locally
// using the same UUID. Returns the canonical UUID from auth-api.
func (s *Syncer) SyncTenant(ctx context.Context, slug string) (uuid.UUID, error) {
	// Fast path: check if tenant already exists locally by slug
	existing, err := s.client.Tenant.Query().Where(enttenant.SlugEQ(slug)).Only(ctx)
	if err == nil {
		// A tenant kept here as not active (a missed approval, 2026-11-25) is read again from
		// auth-api, at most once a minute per tenant; a failure leaves it as it was.
		if existing.Status != "active" && s.dueRecheck(slug) {
			if rerr := s.Refresh(ctx, slug); rerr != nil {
				s.logger.Debug("tenant status recheck failed", zap.String("slug", slug), zap.Error(rerr))
			}
		}
		return existing.ID, nil
	}

	// Fetch from auth-api
	remote, err := s.fetchFromAuth(slug)
	if err != nil {
		return uuid.Nil, err
	}

	realID, err := uuid.Parse(remote.ID)
	if err != nil {
		return uuid.Nil, fmt.Errorf("invalid tenant UUID %q: %w", remote.ID, err)
	}

	// Check if exists by UUID (may have been created via NATS event)
	existingByID, _ := s.client.Tenant.Get(ctx, realID)
	if existingByID != nil {
		// Update with latest data from auth-api
		upd := s.client.Tenant.UpdateOneID(realID).
			SetSlug(remote.Slug).
			SetName(s.resolveName(remote)).
			SetStatus(remote.Status)

		if remote.Country != "" {
			upd = upd.SetCountry(remote.Country)
		}

		// Update WhatsApp if available; an empty one takes the sign-up number.
		if remote.Owner != nil && remote.Owner.Phone != "" {
			if clean, err := CleanPhone(remote.Owner.Phone); err == nil && clean != "" {
				upd = upd.SetWhatsappNumber(clean)
			}
		} else if existingByID.WhatsappNumber == nil || *existingByID.WhatsappNumber == "" {
			if wa := signupWhatsApp(remote); wa != "" {
				upd = upd.SetWhatsappNumber(wa)
			}
		}

		// The account's metadata fills only missing keys. The local row's metadata is the base, so a
		// slug rename never drops profile edits or the Marketing OS brand context.
		flpTenant := isFLPTenant(remote.Slug, remote.Metadata)
		meta := existingByID.Metadata
		if flpTenant {
			meta = mergeMissing(meta, remote.Metadata)
			if looksLikeDistribID(remote.Slug) {
				upd = upd.SetFboDistribID(remote.Slug)
			}
		}
		upd = upd.SetMetadata(withSignupDefaults(meta, remote, remote.Slug, flpTenant || existingByID.BusinessType == BusinessTypeFLP))

		if _, err := upd.Save(ctx); err != nil {
			s.logger.Warn("tenant update failed", zap.String("slug", slug), zap.Error(err))
		}
		return realID, nil
	}

	// Create tenant with the same UUID as auth-api
	name := s.resolveName(remote)
	meta := remote.Metadata
	if meta == nil {
		meta = make(map[string]any)
	}

	// Only Forever distributors are FLP. The schema default is "flp", so it is set
	// explicitly here; before 2026-10-23 every synced tenant was created as FLP.
	flp := isFLPTenant(remote.Slug, remote.Metadata)
	businessType := BusinessTypeGeneric
	if flp {
		businessType = BusinessTypeFLP
	} else if bt, _ := remote.Metadata["business_type"].(string); bt != "" {
		// A known type in the auth metadata (restaurant, pharmacy...) is kept (Sprint 7 #32).
		if known, ok := NormalizeBusinessType(bt); ok {
			businessType = known
		}
	}

	builder := s.client.Tenant.Create().
		SetID(realID).
		SetSlug(remote.Slug).
		SetName(name).
		SetStatus(remote.Status).
		SetBusinessType(businessType)

	if remote.Country != "" {
		builder = builder.SetCountry(remote.Country)
	}

	// For FBO tenants, the slug IS the distrib_id. The Forever defaults are inherited
	// when read (shareddefaults.Meta), never copied here.
	if flp {
		if looksLikeDistribID(remote.Slug) {
			builder = builder.SetFboDistribID(remote.Slug)
		}
	}

	// The sign-up's email, WhatsApp number and (Forever) /p page fill the public profile (signup_defaults.go).
	builder = builder.SetMetadata(withSignupDefaults(meta, remote, remote.Slug, flp))
	if wa := signupWhatsApp(remote); wa != "" {
		builder = builder.SetWhatsappNumber(wa)
	}

	if _, err := builder.Save(ctx); err != nil {
		return uuid.Nil, fmt.Errorf("create tenant: %w", err)
	}

	s.logger.Info("tenant synced from auth-api",
		zap.String("slug", slug),
		zap.String("id", realID.String()),
		zap.String("name", name),
	)

	// Record the tenant's owner (the tenant admin) as a CUSTOMER in the PLATFORM CRM — a tenant is
	// Codevertex's customer at the platform level. Tenant end-customers are synced separately into
	// their own tenant's CRM (by ordering/pos on transaction). Best-effort; never fails the sync.
	s.upsertPlatformCustomer(ctx, remote)

	// Seed the tenant's shared "Walk-in" customer so over-the-counter sales without a named customer
	// (e.g. pos on-account) can be attributed to it. Idempotent; best-effort. pos-api/treasury also
	// upsert/lookup this same contact by walkInPhone on demand, so existing tenants self-heal too.
	s.createWalkInContactIfMissing(ctx, realID)

	if err := s.mirrorBrand(ctx, remote); err != nil {
		s.logger.Warn("account brand not mirrored", zap.String("tenant", realID.String()), zap.Error(err))
	}

	// The default lead follow-up is inherited from the platform template (leadresponse.FollowUpFor);
	// nothing is copied for a new tenant (owner, 2026-12-02).
	return realID, nil
}

// upsertPlatformCustomer records a tenant's owner as a customer contact under the PLATFORM tenant's
// CRM scope. Idempotent (dedups by email/phone). Skips the platform tenant itself and owners with no
// contact info. This is how tenant ADMINS (Codevertex's customers) reach the CRM — distinct from
// tenant END-customers (synced into their tenant's CRM on order) and from platform owners / tenant
// staff, who are never recorded as customers.
func (s *Syncer) upsertPlatformCustomer(ctx context.Context, remote *authTenant) {
	if remote == nil || remote.Owner == nil {
		return
	}
	owner := remote.Owner
	if owner.Email == "" && owner.Phone == "" {
		return
	}
	if s.platformTenantSlug == "" || remote.Slug == s.platformTenantSlug {
		return // don't record the platform tenant's own owner as its own customer
	}

	platform, err := s.client.Tenant.Query().Where(enttenant.SlugEQ(s.platformTenantSlug)).Only(ctx)
	if err != nil {
		s.logger.Warn("platform CRM: platform tenant not found; skipping owner contact",
			zap.String("platform_slug", s.platformTenantSlug), zap.Error(err))
		return
	}

	cleanPhone := ""
	if owner.Phone != "" {
		if c, perr := CleanPhone(owner.Phone); perr == nil {
			cleanPhone = c
		}
	}

	// The owner is linked to their business, so a booking from them reads as an existing customer
	// (owner, 2026-12-02).
	link := map[string]any{contacts.MetaLinkedTenantID: remote.ID, contacts.MetaLinkedTenantSlug: remote.Slug,
		contacts.MetaPlatformRole: contacts.RoleTenantOwner}
	emailKey, phoneKey := contacts.NormalizedKeys(owner.Email, cleanPhone)
	if emailKey == "" && phoneKey == "" {
		return
	}

	// Dedup on the normalised keys (any case, last nine digits) within the platform tenant, so an
	// owner already in the CRM is patched, never copied.
	people, err := contacts.PersonContacts(ctx, s.client, platform.ID, emailKey, phoneKey)
	if err != nil {
		s.logger.Warn("platform CRM: owner contact lookup failed", zap.String("tenant_slug", remote.Slug), zap.Error(err))
		return
	}
	if len(people) == 0 {
		// Rows saved before the normalised columns were filled match on the raw columns.
		if emailKey != "" {
			if c, e := s.client.Contact.Query().Where(contact.TenantID(platform.ID), contact.EmailEqualFold(owner.Email)).First(ctx); e == nil {
				people = append(people, c)
			}
		}
		if len(people) == 0 && cleanPhone != "" {
			if c, e := s.client.Contact.Query().Where(contact.TenantID(platform.ID), contact.PhoneEQ(cleanPhone)).First(ctx); e == nil {
				people = append(people, c)
			}
		}
	}
	if len(people) > 0 {
		if err := patchOwnerContact(ctx, s.client, people[0], emailKey, phoneKey, link); err != nil {
			s.logger.Warn("platform CRM: owner contact patch failed", zap.String("tenant_slug", remote.Slug), zap.Error(err))
		}
		return
	}

	builder := s.client.Contact.Create().SetTenantID(platform.ID).SetContactType("customer").
		SetLifecycleStage("customer").SetMetadata(link)
	if owner.Email != "" {
		builder = builder.SetEmail(owner.Email)
	}
	if emailKey != "" {
		builder = builder.SetEmailNormalized(emailKey)
	}
	if cleanPhone != "" {
		builder = builder.SetPhone(cleanPhone)
	}
	if phoneKey != "" {
		builder = builder.SetPhoneSubscriberDigits(phoneKey)
	}
	if owner.FirstName != "" {
		builder = builder.SetFirstName(owner.FirstName)
	}
	if owner.LastName != "" {
		builder = builder.SetLastName(owner.LastName)
	}
	created, err := builder.Save(ctx)
	if err != nil {
		s.logger.Warn("platform CRM: upsert owner contact failed",
			zap.String("tenant_slug", remote.Slug), zap.Error(err))
		return
	}
	// One person across tenants: the owner's platform contact links to the same person as their
	// contacts at other tenants (persons phase 3).
	contacts.NewService(s.client, s.logger).LinkPerson(ctx, created)
	s.logger.Info("platform CRM: tenant owner recorded as platform customer",
		zap.String("tenant_slug", remote.Slug))
}

// patchOwnerContact brings an owner contact found in the platform CRM up to date: the missing
// normalised columns filled (when no other contact holds the key), lifecycle customer unless it is
// already customer or evangelist, and the tenant link merged into its metadata.
func patchOwnerContact(ctx context.Context, db *ent.Client, c *ent.Contact, emailKey, phoneKey string, link map[string]any) error {
	u := db.Contact.UpdateOne(c)
	if c.EmailNormalized == nil && emailKey != "" && c.Email != nil && strings.EqualFold(strings.TrimSpace(*c.Email), emailKey) {
		if taken, _ := db.Contact.Query().Where(contact.TenantID(c.TenantID), contact.EmailNormalized(emailKey)).Exist(ctx); !taken {
			u.SetEmailNormalized(emailKey)
		}
	}
	if c.PhoneSubscriberDigits == nil && phoneKey != "" && c.Phone != nil {
		if _, k := contacts.NormalizedKeys("", *c.Phone); k == phoneKey {
			if taken, _ := db.Contact.Query().Where(contact.TenantID(c.TenantID), contact.PhoneSubscriberDigits(phoneKey)).Exist(ctx); !taken {
				u.SetPhoneSubscriberDigits(phoneKey)
			}
		}
	}
	if c.LifecycleStage != "customer" && c.LifecycleStage != "evangelist" {
		u.SetLifecycleStage("customer")
	}
	meta := map[string]any{}
	for k, v := range c.Metadata {
		meta[k] = v
	}
	for k, v := range link {
		meta[k] = v
	}
	return u.SetMetadata(meta).Exec(ctx)
}

// walkInPhone is the well-known sentinel identifier for the shared per-tenant "Walk-in" customer.
// pos-api/treasury upsert and look this contact up by this exact phone, so it must stay in sync.
const walkInPhone = "+000000000000"

// walkInDigits is walkInPhone's dedup key (its last nine digits), so contacts.Service.Create and
// the walk-in lookups agree on one row.
const walkInDigits = "000000000"

// createWalkInContactIfMissing seeds a shared "Walk-in Customer" contact for a tenant (idempotent by
// phone) so transactions that need a customer but have none can be attributed to it. Best-effort.
func (s *Syncer) createWalkInContactIfMissing(ctx context.Context, tenantID uuid.UUID) {
	if _, e := s.client.Contact.Query().
		Where(contact.TenantID(tenantID), contact.PhoneEQ(walkInPhone)).First(ctx); e == nil {
		return // already exists
	}
	if _, err := s.client.Contact.Create().
		SetTenantID(tenantID).
		SetContactType("customer").
		SetFirstName("Walk-in").
		SetLastName("Customer").
		SetPhone(walkInPhone).
		SetPhoneSubscriberDigits(walkInDigits).
		SetMetadata(map[string]any{"is_default_walkin": true}).
		Save(ctx); err != nil {
		s.logger.Warn("CRM: seed walk-in customer failed",
			zap.String("tenant_id", tenantID.String()), zap.Error(err))
		return
	}
	s.logger.Info("CRM: seeded walk-in customer", zap.String("tenant_id", tenantID.String()))
}

// EnsureWalkInForAllTenants backfills the shared Walk-in customer for every existing tenant. Run once
// at boot so tenants synced BEFORE walk-in seeding existed (e.g. the demo tenant) also get one, rather
// than relying on lazy on-demand creation. Idempotent and best-effort.
func (s *Syncer) EnsureWalkInForAllTenants(ctx context.Context) {
	tenants, err := s.client.Tenant.Query().All(ctx)
	if err != nil {
		s.logger.Warn("CRM: walk-in backfill — list tenants failed", zap.Error(err))
		return
	}
	for _, t := range tenants {
		s.createWalkInContactIfMissing(ctx, t.ID)
	}
	s.logger.Info("CRM: walk-in backfill complete", zap.Int("tenants", len(tenants)))
}

// resolveName picks the best display name: owner full name > tenant name.
func (s *Syncer) resolveName(remote *authTenant) string {
	if remote.Owner != nil {
		full := ""
		if remote.Owner.FirstName != "" {
			full = remote.Owner.FirstName
		}
		if remote.Owner.LastName != "" {
			if full != "" {
				full += " "
			}
			full += remote.Owner.LastName
		}
		if full != "" {
			return full
		}
	}
	return remote.Name
}

// ErrUnknownTenant is returned for a slug auth-api does not know (or one that is not a valid
// slug at all), without asking auth-api again while the slug sits in the negative cache.
var ErrUnknownTenant = errors.New("unknown tenant")

// validSlug is the tenant slug shape auth-api issues. Anything else is refused before any
// request, so a slug taken from a public URL can never steer the call to another auth-api path.
var validSlug = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,99}$`)

// unknownSlugTTL is how long a slug auth-api answered 404 for is remembered. Public routes sync
// tenants just in time, so without it every request for a made-up slug cost an auth-api call.
const (
	unknownSlugTTL     = 5 * time.Minute
	unknownSlugMaxKeys = 10_000
)

var unknownSlugs = struct {
	sync.Mutex
	until map[string]time.Time
}{until: map[string]time.Time{}}

func slugKnownMissing(slug string, now time.Time) bool {
	unknownSlugs.Lock()
	defer unknownSlugs.Unlock()
	t, ok := unknownSlugs.until[slug]
	if ok && now.After(t) {
		delete(unknownSlugs.until, slug)
		return false
	}
	return ok
}

func rememberMissingSlug(slug string, now time.Time) {
	unknownSlugs.Lock()
	defer unknownSlugs.Unlock()
	if len(unknownSlugs.until) >= unknownSlugMaxKeys {
		// Bounded memory: start over rather than track an attacker's whole slug list.
		unknownSlugs.until = map[string]time.Time{}
	}
	unknownSlugs.until[slug] = now.Add(unknownSlugTTL)
}

func (s *Syncer) fetchFromAuth(slug string) (*authTenant, error) {
	if !validSlug.MatchString(slug) {
		return nil, fmt.Errorf("%w: %q is not a tenant slug", ErrUnknownTenant, slug)
	}
	if slugKnownMissing(slug, time.Now()) {
		return nil, fmt.Errorf("%w: %q", ErrUnknownTenant, slug)
	}
	resp, err := s.httpClient.Get(fmt.Sprintf("%s/api/v1/tenants/by-slug/%s", s.authAPIURL, url.PathEscape(slug)))
	if err != nil {
		return nil, fmt.Errorf("fetch tenant from auth-api: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		rememberMissingSlug(slug, time.Now())
		return nil, fmt.Errorf("%w: %q", ErrUnknownTenant, slug)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("auth-api returned %d for tenant %q", resp.StatusCode, slug)
	}
	var remote authTenant
	if err := json.NewDecoder(resp.Body).Decode(&remote); err != nil {
		return nil, fmt.Errorf("decode auth-api response: %w", err)
	}
	return &remote, nil
}

// AuthProfile is the business identity auth-api holds for a tenant, read to pre-fill
// MarketFlow's profile and brand context. auth-api stays its owner; nothing here is stored.
type AuthProfile struct {
	Name         string   `json:"name"`
	Country      string   `json:"country,omitempty"`
	LogoURL      string   `json:"logo_url,omitempty"`
	Website      string   `json:"website,omitempty"`
	Storefront   string   `json:"storefront_domain,omitempty"`
	ContactEmail string   `json:"contact_email,omitempty"`
	ContactPhone string   `json:"contact_phone,omitempty"`
	UseCases     []string `json:"use_cases,omitempty"`
	OrgSize      string   `json:"org_size,omitempty"`
	PrimaryColor string   `json:"primary_color,omitempty"`
	// Address and City are the head office outlet's (auth-api owns outlets): is_hq, else the first
	// active outlet. Empty when the tenant has no outlet with an address.
	Address string `json:"address,omitempty"`
	City    string `json:"city,omitempty"`
	// Mailboxes are the dedicated sales, legal and billing addresses from metadata "mailboxes".
	Mailboxes map[string]string `json:"mailboxes,omitempty"`
}

// metadataMailboxes reads auth-api's tenant metadata "mailboxes" ({"sales": "...", ...}).
func metadataMailboxes(meta map[string]any) map[string]string {
	in, _ := meta["mailboxes"].(map[string]any)
	out := map[string]string{}
	for k, v := range in {
		if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
			out[k] = strings.TrimSpace(s)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// AuthProfile reads a tenant's business details from auth-api, bounded by ctx, and reuses a
// copy read in the last authProfileTTL. A failed read is never cached.
func (s *Syncer) AuthProfile(ctx context.Context, slug string) (*AuthProfile, error) {
	if v, ok := s.profiles.Load(slug); ok {
		if c := v.(cachedProfile); time.Since(c.at) < authProfileTTL {
			cp := *c.p
			return &cp, nil
		}
	}
	p, err := s.fetchAuthProfile(ctx, slug)
	if err != nil {
		return nil, err
	}
	s.profiles.Store(slug, cachedProfile{p: p, at: time.Now()})
	cp := *p
	return &cp, nil
}

// ProfileReadAt is when this process last read the tenant's account details; false when it has not.
func (s *Syncer) ProfileReadAt(slug string) (time.Time, bool) {
	if v, ok := s.profiles.Load(slug); ok {
		return v.(cachedProfile).at, true
	}
	return time.Time{}, false
}

// Refresh reads a tenant auth-api already gave us again: its status (auth-api owns it) is brought
// in line and the cached account details (branding, contacts, address) are dropped. The name,
// country and WhatsApp number are left alone, because a business edits its own in MarketFlow.
func (s *Syncer) Refresh(ctx context.Context, slug string) error {
	remote, err := s.fetchFromAuth(slug)
	if err != nil {
		return err
	}
	id, err := uuid.Parse(remote.ID)
	if err != nil {
		return fmt.Errorf("invalid tenant UUID %q: %w", remote.ID, err)
	}
	s.profiles.Delete(slug)
	// The owner's platform CRM contact follows auth-api too (new owner email or phone, the link).
	s.upsertPlatformCustomer(ctx, remote)
	s.fillSignupDefaults(ctx, id, remote)
	if err := s.mirrorBrand(ctx, remote); err != nil {
		return err
	}
	if remote.Status == "" {
		return nil
	}
	_, err = s.client.Tenant.Update().
		Where(enttenant.ID(id), enttenant.SlugEQ(slug), enttenant.StatusNEQ(remote.Status)).
		SetStatus(remote.Status).Save(ctx)
	return err
}

func (s *Syncer) fetchAuthProfile(ctx context.Context, slug string) (*AuthProfile, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("%s/api/v1/tenants/by-slug/%s", s.authAPIURL, url.PathEscape(slug)), nil)
	if err != nil {
		return nil, err
	}
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch tenant from auth-api: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("auth-api returned %d for tenant %q", resp.StatusCode, slug)
	}
	var t authTenant
	if err := json.NewDecoder(resp.Body).Decode(&t); err != nil {
		return nil, fmt.Errorf("decode auth-api response: %w", err)
	}
	p := &AuthProfile{
		Name: t.Name, Country: t.Country, LogoURL: t.LogoURL, Website: t.Website, Storefront: t.StorefrontDomain,
		ContactEmail: t.ContactEmail, ContactPhone: t.ContactPhone, OrgSize: t.OrgSize,
		Mailboxes: metadataMailboxes(t.Metadata),
	}
	for _, u := range append([]string{t.UseCase}, t.UseCases...) {
		if u = strings.TrimSpace(u); u != "" && !slices.Contains(p.UseCases, u) {
			p.UseCases = append(p.UseCases, u)
		}
	}
	if c, ok := t.BrandColors["primary"].(string); ok {
		p.PrimaryColor = c
	}
	p.Address, p.City = s.hqOutlet(ctx, slug)
	return p, nil
}

// dueRecheck reports whether a non-active tenant may be read again now, and records it.
func (s *Syncer) dueRecheck(slug string) bool {
	now := time.Now()
	if v, ok := s.rechecked.Load(slug); ok && now.Sub(v.(time.Time)) < recheckEvery {
		return false
	}
	s.rechecked.Store(slug, now)
	return true
}

// GetOrSync returns a tenant by ID, syncing by slug if not found locally.
func (s *Syncer) GetOrSync(ctx context.Context, tenantID uuid.UUID, slug string) (*ent.Tenant, error) {
	t, err := s.client.Tenant.Get(ctx, tenantID)
	if err == nil {
		return t, nil
	}
	if slug != "" {
		_, syncErr := s.SyncTenant(ctx, slug)
		if syncErr != nil {
			return nil, fmt.Errorf("sync tenant %q: %w", slug, syncErr)
		}
		return s.client.Tenant.Get(ctx, tenantID)
	}
	return nil, fmt.Errorf("tenant %s not found and no slug for sync", tenantID)
}

// looksLikeDistribID checks if a slug is a numeric FBO distributor ID.
func looksLikeDistribID(s string) bool { return flp.IsDistribID(s) }

// authOutlet is one outlet of auth-api's public GET /api/v1/tenants/{slug}/outlets.
type authOutlet struct {
	Address  string         `json:"address"`
	IsHQ     bool           `json:"is_hq"`
	Status   string         `json:"status"`
	Metadata map[string]any `json:"metadata"`
}

// hqOutlet reads the head office's address and city from auth-api's public outlet list: the
// outlet marked is_hq, else the first active one with an address. Best effort: a failed read
// leaves both empty and the profile keeps the rest of its facts.
func (s *Syncer) hqOutlet(ctx context.Context, slug string) (address, city string) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("%s/api/v1/tenants/%s/outlets", s.authAPIURL, url.PathEscape(slug)), nil)
	if err != nil {
		return "", ""
	}
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return "", ""
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", ""
	}
	var list []authOutlet
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&list); err != nil {
		return "", ""
	}
	return pickHQ(list)
}

// pickHQ chooses the head office: is_hq first, else the first active outlet with an address.
func pickHQ(list []authOutlet) (address, city string) {
	var pick *authOutlet
	for i := range list {
		o := &list[i]
		if strings.TrimSpace(o.Address) == "" || (o.Status != "" && o.Status != "active") {
			continue
		}
		if o.IsHQ {
			pick = o
			break
		}
		if pick == nil {
			pick = o
		}
	}
	if pick == nil {
		return "", ""
	}
	c, _ := pick.Metadata["city"].(string)
	return strings.TrimSpace(pick.Address), strings.TrimSpace(c)
}

// AccountFacts is the account record as marketingos reads it for business facts: the auth-api
// profile with the head office's address.
func (s *Syncer) AccountFacts(ctx context.Context, slug string) (marketingos.AccountFacts, error) {
	p, err := s.AuthProfile(ctx, slug)
	if err != nil || p == nil {
		return marketingos.AccountFacts{}, fmt.Errorf("account facts: %w", err)
	}
	return marketingos.AccountFacts{Name: p.Name, Phone: p.ContactPhone, Email: p.ContactEmail, Website: p.Website,
		Storefront: p.Storefront, Address: p.Address, City: p.City, UseCases: p.UseCases, Mailboxes: p.Mailboxes}, nil
}
