// Package salesplay is how the assistant sells for a business: how it delivers and what couriers
// charge, the proof it may tell, and the next step it offers a visitor for each kind of question
// (owner, 2026-12-31). Every business type has its own default; the platform and the business can
// change any field of it in service config, and nothing is copied into a business.
//
// The delivery words and courier charges are information for a conversation. The fee of an order is
// never taken from here: logistics-api owns delivery areas and fees, and a business with areas there
// is described from them (marketingos/business_offer.go).
package salesplay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
)

// Key holds a business's own fields (tenant row), and every business's (platform row). A platform
// row Key+"."+<business type> changes one type. Each is a JSON object with the fields of Play; a
// field that is set replaces the one below it whole.
const Key = "sales.play"

// Topics a visitor's question can have; marketflow-ai (internal/rag/closing.go) finds the topic and
// offers the step made for it.
const (
	TopicBuy      = "buy"      // a price, an order, a delivery, a booking
	TopicAdvice   = "advice"   // which one fits me
	TopicHealth   = "health"   // an illness, a medicine, pregnancy
	TopicBusiness = "business" // how the business works, who you are, joining
)

// Play is the sales play of one business.
type Play struct {
	// Delivery is how the business delivers, in words the assistant may state as true.
	Delivery string    `json:"delivery,omitempty"`
	Couriers []Courier `json:"couriers,omitempty"`
	Proof    []Proof   `json:"proof,omitempty"`
	Steps    []Step    `json:"steps,omitempty"`
}

// Courier is one way a parcel travels and what it usually costs the customer.
type Courier struct {
	Name string `json:"name"`
	// Price is the usual charge in words ("about KES 300"); empty means it is confirmed per town.
	Price string `json:"price,omitempty"`
	// Towns it serves. Empty means the whole country.
	Towns []string `json:"towns,omitempty"`
	Note  string   `json:"note,omitempty"`
}

// Proof is a published story or fact, with where it can be read.
type Proof struct {
	Text   string `json:"text"`
	Source string `json:"source,omitempty"`
	URL    string `json:"url,omitempty"`
}

// Step is the next step offered for a topic: a short form whose benefit is what the business really
// does with the answers.
type Step struct {
	Key    string   `json:"key"`
	Topics []string `json:"topics"`
	// Goal is what the assistant works towards in her own words.
	Goal    string `json:"goal"`
	Title   string `json:"title"`
	Benefit string `json:"benefit"`
	Button  string `json:"button"`
	Done    string `json:"done"`
	// ToDo is what the business then has to do, shown to it with the lead, so the promise is kept.
	ToDo string `json:"to_do,omitempty"`
	// Ask is the one question besides name, email and phone.
	Ask Field `json:"ask"`
}

// Field is a form field.
type Field struct {
	Name        string   `json:"name"`
	Label       string   `json:"label"`
	Placeholder string   `json:"placeholder,omitempty"`
	Options     []string `json:"options,omitempty"`
}

// Limits of what a business can save.
const (
	MaxDelivery = 600
	MaxCouriers = 12
	MaxTowns    = 60
	MaxProof    = 8
	maxText     = 300
	maxShort    = 80
	maxURL      = 500
)

// ErrInvalid is a play that cannot be saved; its text is shown to the owner.
var ErrInvalid = errors.New("invalid sales play")

// Load is the business's play: the type's default, then the platform's fields, then its own.
func Load(ctx context.Context, db *ent.Client, tenantID uuid.UUID, businessType string) Play {
	p := Default(businessType)
	if t := strings.ToLower(strings.TrimSpace(businessType)); t != "" {
		p = p.with(svcconfig.Object(ctx, db, uuid.Nil, Key+"."+t))
	}
	return p.with(svcconfig.Object(ctx, db, tenantID, Key))
}

// with lays the fields set in m over the play. A field of the wrong shape is ignored.
func (p Play) with(m map[string]any) Play {
	for k, v := range m {
		raw, err := json.Marshal(map[string]any{k: v})
		if err != nil {
			continue
		}
		next := p
		switch k {
		case "couriers":
			next.Couriers = nil
		case "proof":
			next.Proof = nil
		case "steps":
			next.Steps = nil
		}
		if json.Unmarshal(raw, &next) == nil {
			p = next
		}
	}
	return p
}

// Own is what a business may change in Settings. A nil field keeps inheriting.
type Own struct {
	Delivery *string    `json:"delivery,omitempty"`
	Couriers *[]Courier `json:"couriers,omitempty"`
	Proof    *[]Proof   `json:"proof,omitempty"`
}

// Clean checks and trims what the owner typed.
func (o Own) Clean() (Own, error) {
	if o.Delivery != nil {
		d := strings.TrimSpace(*o.Delivery)
		if utf8.RuneCountInString(d) > MaxDelivery {
			return o, fmt.Errorf("%w: keep how you deliver under %d characters", ErrInvalid, MaxDelivery)
		}
		o.Delivery = &d
	}
	if o.Couriers != nil {
		if len(*o.Couriers) > MaxCouriers {
			return o, fmt.Errorf("%w: at most %d couriers", ErrInvalid, MaxCouriers)
		}
		out := []Courier{}
		for _, c := range *o.Couriers {
			c.Name, c.Price, c.Note = clip(c.Name, maxShort), clip(c.Price, maxShort), clip(c.Note, maxText)
			if c.Name == "" {
				continue
			}
			c.Towns = towns(c.Towns)
			out = append(out, c)
		}
		o.Couriers = &out
	}
	if o.Proof != nil {
		if len(*o.Proof) > MaxProof {
			return o, fmt.Errorf("%w: at most %d stories", ErrInvalid, MaxProof)
		}
		out := []Proof{}
		for _, s := range *o.Proof {
			s.Text, s.Source, s.URL = clip(s.Text, maxText), clip(s.Source, maxShort), strings.TrimSpace(s.URL)
			if s.Text == "" {
				continue
			}
			if s.URL != "" && !webURL(s.URL) {
				return o, fmt.Errorf("%w: the link of a story must start with https://", ErrInvalid)
			}
			out = append(out, s)
		}
		o.Proof = &out
	}
	return o, nil
}

// Save stores the business's own fields; a field equal to the inherited one is not stored, so the
// business keeps following the default. Fields outside Own (steps) are kept as they are.
func Save(ctx context.Context, db *ent.Client, tenantID uuid.UUID, businessType string, o Own) error {
	o, err := o.Clean()
	if err != nil {
		return err
	}
	inherited := Load(ctx, db, uuid.Nil, businessType)
	own := map[string]any{}
	if raw := svcconfig.TenantValue(ctx, db, tenantID, Key); raw != "" {
		_ = json.Unmarshal([]byte(raw), &own)
	}
	set := func(k string, v, base any) {
		if same(v, base) {
			delete(own, k)
			return
		}
		own[k] = v
	}
	if o.Delivery != nil {
		set("delivery", *o.Delivery, inherited.Delivery)
	}
	if o.Couriers != nil {
		set("couriers", *o.Couriers, inherited.Couriers)
	}
	if o.Proof != nil {
		set("proof", *o.Proof, inherited.Proof)
	}
	if len(own) == 0 {
		return svcconfig.ClearTenant(ctx, db, tenantID, Key)
	}
	data, err := json.Marshal(own)
	if err != nil {
		return err
	}
	return svcconfig.SetTenant(ctx, db, tenantID, Key, string(data), "How the assistant sells: delivery, couriers and stories, set in Settings > Marketing context")
}

// ToDo is what the business has to do after the step with this key; "" for an unknown one.
func (p Play) ToDo(key string) string {
	for _, s := range p.Steps {
		if s.Key == key {
			return s.ToDo
		}
	}
	return ""
}

// DeliveryText is the delivery words and the courier charges as one text, for the knowledge base.
func (p Play) DeliveryText() string {
	var b strings.Builder
	b.WriteString(strings.TrimSpace(p.Delivery))
	for i, c := range p.Couriers {
		if i == 0 {
			b.WriteString("\n\nUsual courier charges:")
		}
		b.WriteString("\n- " + c.Name)
		if len(c.Towns) > 0 {
			b.WriteString(" (" + strings.Join(c.Towns, ", ") + ")")
		} else {
			b.WriteString(" (countrywide)")
		}
		if c.Price != "" {
			b.WriteString(": " + c.Price)
		} else {
			b.WriteString(": confirmed for the town")
		}
		if c.Note != "" {
			b.WriteString(". " + c.Note)
		}
	}
	return strings.TrimSpace(b.String())
}

func same(a, b any) bool {
	x, err1 := json.Marshal(a)
	y, err2 := json.Marshal(b)
	if err1 != nil || err2 != nil {
		return false
	}
	// An empty list and none say the same.
	return string(x) == string(y) || (empty(x) && empty(y))
}

func empty(raw []byte) bool { s := string(raw); return s == "null" || s == "[]" || s == `""` }

func clip(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > n {
		return strings.TrimSpace(string(r[:n]))
	}
	return s
}

func towns(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, t := range in {
		t = clip(t, 40)
		if k := strings.ToLower(t); t != "" && !seen[k] && len(out) < MaxTowns {
			seen[k] = true
			out = append(out, t)
		}
	}
	return out
}

func webURL(s string) bool {
	u, err := url.Parse(s)
	return err == nil && u.Scheme == "https" && u.Host != "" && len(s) <= maxURL
}
