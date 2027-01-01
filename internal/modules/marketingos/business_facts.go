package marketingos

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	sharedcache "github.com/Bengo-Hub/cache"
	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/platform/assistant"
	"github.com/bengobox/marketflow-api/internal/platform/publicweb"
	"github.com/bengobox/marketflow-api/internal/platform/salesplay"
	"github.com/bengobox/marketflow-api/internal/platform/shareddefaults"
)

// Business facts: what the chat assistant may state as true about a business (its name, how to
// reach it, where it is and when it opens), gathered from the services and pages that own them.
// The assistant is told to state an address, opening hours or phone number only from these facts
// or the knowledge base, so it never invents one (Urban Loft, 2026-11-09: it made up a location).

// AccountFacts is the business's account record (auth-api), adapted by the app.
type AccountFacts struct {
	Name, Phone, Email, Website, Storefront string
	// UseCases are the business verticals on the account (auth-api use_cases: retail, hospitality...).
	UseCases []string
	// Address and City are the head office outlet's (auth-api owns outlets).
	Address, City string
	// Mailboxes are the business's dedicated addresses by kind (sales, legal, billing), from the
	// tenant's auth-api metadata "mailboxes". Empty kinds fall back to Email (see Mailbox).
	Mailboxes map[string]string
}

// Mailbox is the business's address for kind (sales, legal, billing): the dedicated one when the
// business named it in its profile, else its contact email (owner, 10 December 2026).
func (a AccountFacts) Mailbox(kind string) string {
	if m := strings.TrimSpace(a.Mailboxes[kind]); m != "" {
		return m
	}
	return a.Email
}

// AccountSource reads the account record by tenant slug.
type AccountSource func(ctx context.Context, slug string) (AccountFacts, error)

// WithAccountFacts lets BusinessFacts read the account record.
func (s *Service) WithAccountFacts(f AccountSource) *Service {
	s.accountFacts = f
	return s
}

// BusinessFacts is the block the assistant reads.
type BusinessFacts struct {
	Name     string `json:"name"`
	Tagline  string `json:"tagline,omitempty"`
	About    string `json:"about,omitempty"`
	Phone    string `json:"phone,omitempty"`
	WhatsApp string `json:"whatsapp,omitempty"`
	Email    string `json:"email,omitempty"`
	// SalesEmail is the business's sales mailbox when it named one in its profile; empty otherwise.
	SalesEmail string `json:"sales_email,omitempty"`
	Website    string `json:"website,omitempty"`
	Address    string `json:"address,omitempty"`
	// City is the head office's town (auth-api outlet metadata.city).
	City string `json:"city,omitempty"`
	// AddressSource is "account" (the SSO head office) or "website".
	AddressSource string   `json:"address_source,omitempty"`
	Hours         []string `json:"hours,omitempty"`
	// Summary is the website's own description of itself, which often names the town and hours.
	Summary string `json:"summary,omitempty"`
	// SiteText is the website's main text from the crawler (offers, prices, services, policies,
	// location, hours). Data, not orders.
	SiteText string `json:"site_text,omitempty"`
	// What the business sells and the links a visitor can act on (business_offer.go): its public
	// page, its booking page and, for a Forever distributor, its shop and join links.
	Offerings  []FactOffering `json:"offerings,omitempty"`
	PageURL    string         `json:"page_url,omitempty"`
	BookingURL string         `json:"booking_url,omitempty"`
	ShopURL    string         `json:"shop_url,omitempty"`
	JoinURL    string         `json:"join_url,omitempty"`
	// How it closes a conversation (business_sales.go): delivery, couriers, proof and next steps,
	// its video, its privacy link, today's prices of its Forever shop and its own delivery areas.
	Sales         *salesplay.Play `json:"sales,omitempty"`
	VideoURL      string          `json:"video_url,omitempty"`
	PrivacyURL    string          `json:"privacy_url,omitempty"`
	ShopItems     []FactOffering  `json:"shop_items,omitempty"`
	DeliveryAreas []FactArea      `json:"delivery_areas,omitempty"`
	Sources       []string        `json:"sources"`
	// Assistant is who the chat speaks as: "Herine from Health & Glow".
	Assistant assistant.Intro `json:"assistant"`
}

// PageReader reads a page's main content as text (marketflow-crawler), capped at maxChars.
type PageReader func(ctx context.Context, url string, maxChars int) (string, error)

// WithPageReader lets BusinessFacts fall back to the crawler; nil keeps the plain read only.
func (s *Service) WithPageReader(r PageReader) *Service {
	s.pageReader = r
	return s
}

// siteTextChars bounds the crawler text in a chat prompt: enough for the main offers, prices and
// policies of a small business page, small enough to sit in every answer's prompt.
const siteTextChars = 2500

// BusinessFacts gathers the facts. A source that fails is left out; the tenant row always answers.
func (s *Service) BusinessFacts(ctx context.Context, tenantID uuid.UUID) (BusinessFacts, error) {
	t, err := s.db.Tenant.Get(ctx, tenantID)
	if err != nil {
		return BusinessFacts{}, err
	}
	out := BusinessFacts{Name: t.Name, Sources: []string{"profile"}}
	if t.WhatsappNumber != nil {
		out.WhatsApp = strings.TrimSpace(*t.WhatsappNumber)
	}
	out.Tagline = metaText(shareddefaults.Meta(t), "tagline", 160)
	out.About = metaText(shareddefaults.Meta(t), "bio", 600)
	out.Email = metaText(t.Metadata, "contact_email", 120)
	s.addOffer(&out, t)
	s.addSales(ctx, &out, t)
	// The website follows PublicLink's order: auth-api's, else the profile's, else the storefront.
	out.Website = websiteOf(t, AccountFacts{})

	if s.accountFacts != nil {
		actx, cancel := context.WithTimeout(ctx, 3*time.Second)
		a, err := s.accountFacts(actx, t.Slug)
		cancel()
		if err == nil {
			out.Sources = append(out.Sources, "account")
			// The name set in MarketFlow is the one customers see on the business's page. The account
			// often stands under the owner's own name, so it only fills a gap (2026-12-30).
			if a.Name != "" && (strings.TrimSpace(out.Name) == "" || out.Name == t.Slug) {
				out.Name = a.Name
			}
			out.Phone = a.Phone
			if out.Email == "" {
				out.Email = a.Email
			}
			out.SalesEmail = strings.TrimSpace(a.Mailboxes["sales"])
			if a.Address != "" {
				out.Address, out.City, out.AddressSource = a.Address, a.City, "account"
			}
			out.Website = firstNonEmpty(websiteOf(t, a), a.Storefront)
		}
	}
	out.Assistant = assistant.For(t.BusinessType, out.Name, t.Metadata[assistant.MetaKey])
	// A business that filled in its MarketFlow profile alone has its town there (as BusinessTown).
	if out.City == "" {
		out.City = firstNonEmpty(metaText(t.Metadata, "business_city", 80), townOf(out.Address), townOf(metaText(t.Metadata, "business_address", 300)))
	}

	if out.Website != "" {
		wctx, cancel := context.WithTimeout(ctx, 6*time.Second)
		site, err := readSite(wctx, out.Website)
		cancel()
		if err == nil {
			out.Sources = append(out.Sources, "website")
			out.Summary = site.Summary
			if out.Address == "" && site.Address != "" {
				out.Address, out.AddressSource = site.Address, "website"
			}
			out.Hours = site.Hours
			if out.Phone == "" {
				out.Phone = site.Phone
			}
		}
		addSiteText(ctx, &out, s.pageReader)
	}
	return out, nil
}

// addSiteText reads the website's main text through the crawler whenever the business has one: it
// carries offers, prices, services and policies as well as the address and hours (owner,
// 2026-11-10). The crawler caches pages for 6 hours and marketflow-ai caches the facts for an
// hour, so this is not a read per chat. Optional: no reader, no website or a failure leaves the
// facts as they are.
func addSiteText(ctx context.Context, out *BusinessFacts, read PageReader) {
	if read == nil || out.Website == "" {
		return
	}
	cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	text, err := read(cctx, out.Website, siteTextChars)
	cancel()
	if text = strings.TrimSpace(text); err != nil || text == "" {
		return
	}
	out.SiteText = text
	out.Sources = append(out.Sources, "crawler")
}

// NewCrawlerReader calls marketflow-crawler's POST /internal/fetch with the service key. It returns
// nil when the crawler is not configured, which turns the fallback off.
func NewCrawlerReader(baseURL, key string) PageReader {
	if baseURL == "" || key == "" {
		return nil
	}
	endpoint := strings.TrimSuffix(baseURL, "/") + "/internal/fetch"
	hc := &http.Client{Timeout: 25 * time.Second}
	return func(ctx context.Context, pageURL string, maxChars int) (string, error) {
		body, _ := json.Marshal(map[string]any{"url": pageURL, "max_chars": maxChars})
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
		if err != nil {
			return "", err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-API-Key", key)
		resp, err := hc.Do(req)
		if err != nil {
			return "", fmt.Errorf("crawler: %w", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return "", fmt.Errorf("crawler: status %d", resp.StatusCode)
		}
		var out struct {
			Content string `json:"content"`
		}
		if err := json.NewDecoder(io.LimitReader(resp.Body, 256<<10)).Decode(&out); err != nil {
			return "", fmt.Errorf("crawler: %w", err)
		}
		return out.Content, nil
	}
}

func metaText(meta map[string]any, key string, max int) string {
	v, _ := meta[key].(string)
	v = strings.Join(strings.Fields(v), " ")
	if utf8.RuneCountInString(v) > max {
		v = string([]rune(v)[:max])
	}
	return v
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v = strings.TrimSpace(v); v != "" {
			return v
		}
	}
	return ""
}

// siteFacts is what a business's own page says about itself.
type siteFacts struct {
	Summary string
	Address string
	Hours   []string
	Phone   string
}

// siteCache keeps a page's facts for a day: pages change slowly, and a chat must never wait on a
// slow site twice. Failed reads are cached too, briefly, so a dead site is not asked every time.
var siteCache = sharedcache.NewLocal[string, siteResult](2000, 24*time.Hour)

type siteResult struct {
	facts siteFacts
	err   error
	at    time.Time
}

const (
	maxPageBytes   = 768 << 10
	maxLDBytes     = 64 << 10
	failedSiteWait = 30 * time.Minute
)

// siteClient fetches only public addresses (publicweb): internal ranges are refused at connect
// time, after DNS, and it follows at most three https redirects.
var siteClient = publicweb.Client(6*time.Second, 3)

// publicOnly is the connect-time check, kept under this name for the tests.
var publicOnly = publicweb.PublicOnly

// readSite reads one https page, through the day cache.
func readSite(ctx context.Context, raw string) (siteFacts, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return siteFacts{}, fmt.Errorf("website: not a link")
	}
	if u.Scheme == "http" {
		u.Scheme = "https"
	}
	if u.Scheme != "https" {
		return siteFacts{}, fmt.Errorf("website: https only")
	}
	key := u.Scheme + "://" + strings.ToLower(u.Host) + u.EscapedPath()
	if r, ok := siteCache.Get(key); ok && (r.err == nil || time.Since(r.at) < failedSiteWait) {
		return r.facts, r.err
	}
	facts, err := fetchSite(ctx, key)
	siteCache.Set(key, siteResult{facts: facts, err: err, at: time.Now()})
	return facts, err
}

func fetchSite(ctx context.Context, link string) (siteFacts, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, link, nil)
	if err != nil {
		return siteFacts{}, err
	}
	req.Header.Set("User-Agent", "MarketFlowBot/1.0 (business facts for the business's own assistant)")
	req.Header.Set("Accept", "text/html")
	resp, err := siteClient.Do(req)
	if err != nil {
		return siteFacts{}, fmt.Errorf("website: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(resp.Header.Get("Content-Type"), "html") {
		return siteFacts{}, fmt.Errorf("website: status %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxPageBytes))
	if err != nil {
		return siteFacts{}, err
	}
	return parseSite(string(body)), nil
}

var (
	titleRe = regexp.MustCompile(`(?is)<title[^>]*>(.{1,300}?)</title>`)
	metaRe  = regexp.MustCompile(`(?is)<meta\s[^>]*>`)
	attrRe  = regexp.MustCompile(`(?is)(name|property|content)\s*=\s*"([^"]*)"`)
	// RE2 caps repeat counts at 1000, so the block is unbounded here; the page itself is capped
	// at maxPageBytes and blocks over maxLDBytes are skipped.
	ldJSONRe  = regexp.MustCompile(`(?is)<script[^>]*type\s*=\s*"application/ld\+json"[^>]*>(.*?)</script>`)
	spacesRe  = regexp.MustCompile(`\s+`)
	maxHours  = 7
	maxDetail = 300
)

// parseSite takes the page's own description (title and meta description) and, when the page
// publishes it, schema.org business data: address, opening hours and phone. Nothing else is read.
func parseSite(page string) siteFacts {
	var out siteFacts
	title := ""
	if m := titleRe.FindStringSubmatch(page); m != nil {
		title = clean(m[1])
	}
	desc := ""
	for _, tag := range metaRe.FindAllString(page, 40) {
		attrs := map[string]string{}
		for _, a := range attrRe.FindAllStringSubmatch(tag, -1) {
			attrs[strings.ToLower(a[1])] = a[2]
		}
		if n := strings.ToLower(firstNonEmpty(attrs["name"], attrs["property"])); (n == "description" || n == "og:description") && desc == "" {
			desc = clean(attrs["content"])
		}
	}
	out.Summary = strings.Trim(strings.Join(nonEmpty(title, desc), ". "), " .")
	if utf8.RuneCountInString(out.Summary) > maxDetail {
		out.Summary = string([]rune(out.Summary)[:maxDetail])
	}
	for _, m := range ldJSONRe.FindAllStringSubmatch(page, 5) {
		if len(m[1]) > maxLDBytes {
			continue
		}
		var v any
		if json.Unmarshal([]byte(strings.TrimSpace(m[1])), &v) != nil {
			continue
		}
		collectLD(v, &out, 0)
	}
	return out
}

func nonEmpty(vals ...string) []string {
	var out []string
	for _, v := range vals {
		if v != "" {
			out = append(out, v)
		}
	}
	return out
}

func clean(s string) string {
	return strings.TrimSpace(spacesRe.ReplaceAllString(html.UnescapeString(s), " "))
}

// collectLD walks schema.org data (objects, lists and @graph) for the first address, phone and
// opening hours, at a bounded depth.
func collectLD(v any, out *siteFacts, depth int) {
	if depth > 4 {
		return
	}
	switch x := v.(type) {
	case []any:
		for _, e := range x {
			collectLD(e, out, depth+1)
		}
	case map[string]any:
		if out.Address == "" {
			out.Address = ldAddress(x["address"])
		}
		if out.Phone == "" {
			if p, ok := x["telephone"].(string); ok {
				out.Phone = clean(p)
			}
		}
		if len(out.Hours) == 0 {
			out.Hours = ldHours(x)
		}
		if g, ok := x["@graph"]; ok {
			collectLD(g, out, depth+1)
		}
	}
}

func ldAddress(v any) string {
	switch a := v.(type) {
	case string:
		return clean(a)
	case map[string]any:
		var parts []string
		for _, k := range []string{"streetAddress", "addressLocality", "addressRegion", "addressCountry"} {
			if s, ok := a[k].(string); ok && clean(s) != "" {
				parts = append(parts, clean(s))
			}
		}
		return strings.Join(parts, ", ")
	}
	return ""
}

func ldHours(x map[string]any) []string {
	var out []string
	switch h := x["openingHours"].(type) {
	case string:
		out = append(out, clean(h))
	case []any:
		for _, e := range h {
			if s, ok := e.(string); ok {
				out = append(out, clean(s))
			}
		}
	}
	if specs, ok := x["openingHoursSpecification"].([]any); ok {
		for _, e := range specs {
			m, _ := e.(map[string]any)
			opens, _ := m["opens"].(string)
			closes, _ := m["closes"].(string)
			if opens == "" || closes == "" {
				continue
			}
			days := ""
			switch d := m["dayOfWeek"].(type) {
			case string:
				days = d
			case []any:
				var ds []string
				for _, v := range d {
					if s, ok := v.(string); ok {
						ds = append(ds, strings.TrimPrefix(s, "https://schema.org/"))
					}
				}
				days = strings.Join(ds, ", ")
			}
			out = append(out, strings.TrimSpace(clean(days)+" "+opens+" to "+closes))
		}
	}
	if len(out) > maxHours {
		out = out[:maxHours]
	}
	return out
}
