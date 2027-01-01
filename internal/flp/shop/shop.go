// Package shop reads the public price list of a Forever store (shop.foreverliving.com) and keeps it
// in service config, so the assistant can answer "how much is it" with today's price and an order
// link (owner, 2026-12-31). One list per store serves every distributor of that country.
package shop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"math"
	"math/rand/v2"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/flp"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
)

const (
	// keyPrefix + store code is the platform row that holds the list.
	keyPrefix = "flp.shop_prices."
	// KeyMaxAge is how old a price may be and still be told to a customer (a Go duration).
	KeyMaxAge = "flp.shop_prices_max_age"
	// DefaultMaxAge lets a week of failed reads pass before prices are left out.
	DefaultMaxAge = 7 * 24 * time.Hour

	entryURL = "https://shop.foreverliving.com/retail/entry/Shop.do"
	maxPage  = 1 << 20
)

// Categories are the shop's own category names.
var Categories = []string{"Drinks", "NutritionalSupplements", "PersonalCare", "BeeProducts", "WeightManagement", "FlawlesBySonya", "ComboPacks", "EssentialOils"}

// Item is one product as the shop shows it.
type Item struct {
	Code       string    `json:"code"`
	Name       string    `json:"name"`
	Category   string    `json:"category"`
	Price      float64   `json:"price"`
	Currency   string    `json:"currency"`
	OutOfStock bool      `json:"out_of_stock,omitempty"`
	ReadAt     time.Time `json:"read_at"`
}

// Label is the price as a customer reads it: "KES 2,899".
func (i Item) Label() string {
	whole := strconv.FormatInt(int64(i.Price), 10)
	for n := len(whole) - 3; n > 0; n -= 3 {
		whole = whole[:n] + "," + whole[n:]
	}
	if cents := int(math.Round((i.Price - math.Floor(i.Price)) * 100)); cents > 0 {
		whole += fmt.Sprintf(".%02d", cents)
	}
	return i.Currency + " " + whole
}

// Load is the store's price list by item code, without prices older than KeyMaxAge.
func Load(ctx context.Context, db *ent.Client, store string) map[string]Item {
	maxAge := svcconfig.Duration(ctx, db, uuid.Nil, KeyMaxAge, DefaultMaxAge, time.Hour, 60*24*time.Hour)
	out := map[string]Item{}
	for _, it := range stored(ctx, db, store) {
		if time.Since(it.ReadAt) <= maxAge {
			out[it.Code] = it
		}
	}
	return out
}

// Priced is a business's featured products (tenant metadata "offerings") with the shop's price on
// those that show none of their own, and out_of_stock where the shop has run out. The list may be
// the shared default, so it is copied, never changed.
func Priced(offerings any, prices map[string]Item) any {
	list, ok := offerings.([]any)
	if !ok || len(prices) == 0 {
		return offerings
	}
	out := make([]any, len(list))
	for i, raw := range list {
		out[i] = raw
		o, _ := raw.(map[string]any)
		code, _ := o["flp_item_code"].(string)
		it, known := prices[strings.TrimSpace(code)]
		if !known {
			continue
		}
		priced := make(map[string]any, len(o)+2)
		for k, v := range o {
			priced[k] = v
		}
		if own, _ := o["price_label"].(string); strings.TrimSpace(own) == "" {
			priced["price_label"] = it.Label()
		}
		if it.OutOfStock {
			priced["out_of_stock"] = true
		}
		out[i] = priced
	}
	return out
}

func stored(ctx context.Context, db *ent.Client, store string) []Item {
	var items []Item
	if raw := svcconfig.Value(ctx, db, uuid.Nil, keyPrefix+store); raw != "" {
		_ = json.Unmarshal([]byte(raw), &items)
	}
	return items
}

// ErrNoPrices means every category answered and none listed a price: the store sells nothing
// online, or its page changed.
var ErrNoPrices = errors.New("the shop lists no prices")

// Reader reads a store. The zero value works.
type Reader struct {
	HTTP *http.Client
	// Base replaces the shop's address in tests.
	Base string
	// Pause is the wait between two pages, and the first wait after a failed one (doubled per try).
	Pause time.Duration
}

const tries = 3

// Refresh reads every category of the store and stores the list. A category that could not be read
// keeps its earlier prices, which age out by themselves; the error names what failed.
func (r Reader) Refresh(ctx context.Context, db *ent.Client, store string) (int, error) {
	fresh := map[string][]Item{}
	var failed []string
	var last error
	for i, cat := range Categories {
		if i > 0 && !sleep(ctx, r.pause()) {
			return 0, ctx.Err()
		}
		items, err := r.category(ctx, store, cat)
		if err != nil {
			failed, last = append(failed, cat), err
			continue
		}
		fresh[cat] = items
	}
	seen := map[string]bool{}
	var list []Item
	for _, cat := range Categories {
		for _, it := range fresh[cat] {
			if !seen[it.Code] {
				seen[it.Code] = true
				list = append(list, it)
			}
		}
	}
	read := len(list)
	if read == 0 {
		if last != nil {
			return 0, fmt.Errorf("store %s: %w", store, last)
		}
		return 0, fmt.Errorf("store %s: %w", store, ErrNoPrices)
	}
	for _, it := range stored(ctx, db, store) {
		if _, ok := fresh[it.Category]; !ok && !seen[it.Code] {
			seen[it.Code] = true
			list = append(list, it)
		}
	}
	sort.Slice(list, func(a, b int) bool { return list[a].Code < list[b].Code })
	data, err := json.Marshal(list)
	if err != nil {
		return 0, err
	}
	if err := svcconfig.SetPlatform(ctx, db, keyPrefix+store, string(data),
		"Prices of the Forever store "+store+", read daily from its public shop pages"); err != nil {
		return 0, err
	}
	if last != nil {
		return read, fmt.Errorf("store %s, not read: %s: %w", store, strings.Join(failed, ", "), last)
	}
	return read, nil
}

func (r Reader) pause() time.Duration {
	if r.Pause > 0 {
		return r.Pause
	}
	return 2 * time.Second
}

// category reads one category page, trying again twice with a growing, uneven wait.
func (r Reader) category(ctx context.Context, store, cat string) ([]Item, error) {
	wait := r.pause()
	var err error
	for i := range tries {
		if i > 0 {
			wait *= 2
			if !sleep(ctx, wait+rand.N(wait/2+1)) {
				return nil, ctx.Err()
			}
		}
		var page string
		if page, err = r.page(ctx, store, cat); err == nil {
			return parse(page, cat, time.Now().UTC()), nil
		}
	}
	return nil, err
}

func (r Reader) page(ctx context.Context, store, cat string) (string, error) {
	base, hc := r.Base, r.HTTP
	if base == "" {
		base = entryURL
	}
	if hc == nil {
		hc = &http.Client{Timeout: 20 * time.Second}
	}
	q := url.Values{"store": {store}, "language": {"en"}, "categoryName": {cat}}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"?"+q.Encode(), nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "MarketFlow/1.0 (daily price check for Forever distributors)")
	resp, err := hc.Do(req)
	if err != nil {
		return "", fmt.Errorf("%s: %w", cat, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("%s: status %d", cat, resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxPage))
	if err != nil {
		return "", fmt.Errorf("%s: %w", cat, err)
	}
	return string(body), nil
}

var (
	nameRe  = regexp.MustCompile(`(?s)^(.{1,200}?)</a>`)
	codeRe  = regexp.MustCompile(`(?s)Item\s*(?:&#035;|&#35;|#)\s*(?:<span[^>]*>)?\s*([0-9A-Z]{2,8})\b`)
	priceRe = regexp.MustCompile(`([0-9][0-9,]*(?:\.[0-9]{1,2})?)\s*([A-Z]{3})\s*<br`)
	tagRe   = regexp.MustCompile(`<[^>]+>`)
)

// parse takes the products of a category page: each starts at its order link.
func parse(page, cat string, now time.Time) []Item {
	var out []Item
	for _, block := range strings.Split(page, `class="orderlink">`)[1:] {
		name, code := nameRe.FindStringSubmatch(block), codeRe.FindStringSubmatchIndex(block)
		if name == nil || code == nil {
			continue
		}
		rest := block[code[1]:]
		price := priceRe.FindStringSubmatch(rest)
		if price == nil {
			continue
		}
		v, err := strconv.ParseFloat(strings.ReplaceAll(price[1], ",", ""), 64)
		title := strings.Join(strings.Fields(html.UnescapeString(tagRe.ReplaceAllString(name[1], " "))), " ")
		if err != nil || v <= 0 || title == "" {
			continue
		}
		c := block[code[2]:code[3]]
		out = append(out, Item{Code: c, Name: displayName(c, title), Category: cat, Price: v, Currency: price[2],
			OutOfStock: strings.Contains(rest, "OUT OF STOCK"), ReadAt: now})
	}
	return out
}

// displayName is the catalogue's name for the code, else the shop's own, out of capitals.
func displayName(code, title string) string {
	for _, p := range flp.OfficialProductCatalog {
		if p.ItemCode == code {
			return p.Name
		}
	}
	words := strings.Fields(title)
	for i, w := range words {
		if len(w) > 2 && w == strings.ToUpper(w) && !strings.ContainsAny(w, "0123456789") {
			words[i] = w[:1] + strings.ToLower(w[1:])
		}
	}
	return strings.Join(words, " ")
}

func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
