package creative

import (
	"context"
	"encoding/json"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
)

// LocalCuesKey is the local cue rules (owner, 2026-11-24, plan item 66 d): short, true writing a
// scene may carry (a plain LIPA HAPA card on a counter), drawn by marketflow-ai only on routes the
// platform lists as rendering text well and kept only when its self-review reads it
// (media/cues.go). marks are third parties' trade marks and the neutral words a drawn scene says
// instead: a model is never asked to draw someone else's name or logo. JSON, tenant over platform.
const LocalCuesKey = "creative.local_cues"

// DefaultLocalCues is the fallback while the platform sets none. The words are true in any such
// scene and carry no number, name, price or opening time.
const DefaultLocalCues = `{"enabled":true,"max_scenes":1,"cues":[
{"match":["counter","cashier","checkout"],"object":"a small plain card standing on the counter","text":"LIPA HAPA","countries":["KE","TZ"]},
{"match":["shop door","shop entrance","shopfront","storefront"],"object":"a small plain sign hanging on the shop door","text":"KARIBU","countries":["KE","TZ"]}],
"marks":{"lipa na m-pesa":"mobile money","m-pesa":"mobile money","mpesa":"mobile money","airtel money":"mobile money","t-kash":"mobile money","safaricom":"mobile phone","airtel":"mobile phone","visa card":"bank card","mastercard":"bank card","kra etims":"tax","etims":"tax",
"hp laptop":"laptop","hp":"computer","dell laptop":"laptop","dell":"computer","lenovo laptop":"laptop","lenovo thinkpad":"laptop","thinkpad":"laptop","lenovo":"computer","apple macbook":"laptop","macbook":"laptop","apple laptop":"laptop","apple iphone":"smartphone","iphone":"smartphone","ipad":"tablet","imac":"desktop computer","apple watch":"smartwatch","apple logo":"plain lid","samsung galaxy":"smartphone","samsung phone":"smartphone","samsung tv":"television","samsung":"device"},
"realism":"Real photo look: natural skin texture with pores, relaxed natural hands with five fingers, every person with their own face and build, believable everyday crowd, one consistent light direction with matching shadows, true scale and perspective, ordinary wear, dust and creases, no plastic sheen, no perfect symmetry, nothing floating or melting. Laptops, phones, screens and other devices are plain, with no brand logo or name on them.",
"streets":{"KE":{"match":["street","road","town","traffic","matatu","bus","car","cars","taxi","boda","boda boda","motorbike","motorcycle","tuk-tuk","tuktuk","parking","highway","stage","junction","roundabout","estate"],
"line":"Kenyan roads: traffic drives on the left in right-hand-drive vehicles; matatus with bright graffiti art, boda boda motorbikes with riders in reflective vests, Toyota saloons, Probox wagons and pickups. Registration plates follow the Kenyan style, white at the front and yellow at the back, a mix of the older K-two-letters-three-digits-letter style and the newer style, always seen at an angle, motion-blurred, muddy or partly covered so no full registration can be read."}},
"scene_rules":[
{"match":["hand","hands","holding","holds","fingers","handing","wraps","wrapping","typing","scrolling","pours","cuts","sews"],"line":"Each hand in view has exactly five fingers, natural in shape and size, none fused, bent or missing."},
{"match":["phone","phones","smartphone","mobile phone","scrolls","scrolling","texting","video call","mobile money","m-pesa","mpesa"],"line":"A phone in use is held the right way up, its screen lit and facing the person using it; never seen from the back while someone scrolls or types, and never dark or switched off."},
{"match":["street","road","town","traffic","matatu","bus","car","cars","taxi","boda","boda boda","motorbike","motorcycle","tuk-tuk","tuktuk","parking","highway","junction","roundabout","vehicle","vehicles"],"countries":["KE"],"line":"Vehicles are recent models as seen on Kenyan roads today, clean and modern, never decades-old cars; registration plates are in the current Kenyan format and stay partly hidden, at an angle or blurred."},
{"match":["m-pesa","mpesa","mobile money","lipa na","stk","stk push","pay by phone","mobile payment","phone payment","paybill","till number"],"shots":["b_roll"],"drop":["matatu","bus","commute","commuter","traffic","boda","street","road"],"line":"The payment is the subject: a customer holds a smartphone the right way up, its lit screen facing them with the payment open, at the business's own counter or at home with the offering, never inside a vehicle or on the street."}]}`

// localCue is one cue; Countries limits it to tenants there (empty: anywhere).
type localCue struct {
	Match     []string `json:"match"`
	Object    string   `json:"object"`
	Text      string   `json:"text"`
	Countries []string `json:"countries,omitempty"`
}

// localCues are the rules sent with a storyboard and a render.
type localCues struct {
	Enabled   bool              `json:"enabled"`
	MaxScenes int               `json:"max_scenes,omitempty"`
	Cues      []localCue        `json:"cues,omitempty"`
	Marks     map[string]string `json:"marks,omitempty"`
	// Realism is the line every generated scene carries against the tells of AI pictures; Streets
	// are the road scene rules by country (traffic side, local vehicles, registration plates always
	// partly hidden so none matches a real one), and Street the one for the tenant's country, which
	// is what marketflow-ai gets (owner, 2026-12-02). A setting that leaves them out keeps the defaults.
	Realism string                 `json:"realism,omitempty"`
	Streets map[string]streetRules `json:"streets,omitempty"`
	Street  *streetRules           `json:"street,omitempty"`
	// SceneRules are lines a generated scene gets when its words match (owner, 2026-12-05): five
	// fingers on every hand, a phone in use lit and the right way up, recent vehicles with the
	// current plate format, a payment shown clearly in the business's own setting (drop takes the
	// commute out of a payment scene's visual). Countries limits a rule like a cue's; marketflow-ai
	// keeps the lines out of the scene cache hash, so a new rule never re-renders a finished scene.
	SceneRules []sceneRule `json:"scene_rules,omitempty"`
}

type sceneRule struct {
	Match     []string `json:"match"`
	Line      string   `json:"line"`
	Drop      []string `json:"drop,omitempty"`
	Shots     []string `json:"shots,omitempty"`
	Countries []string `json:"countries,omitempty"`
}

type streetRules struct {
	Match []string `json:"match"`
	Line  string   `json:"line"`
}

// localCuesFor is the rules in force with the cues of the tenant's country. A setting that leaves
// out cues or marks keeps the default ones, so turning the cues off never lets a trade mark through.
func localCuesFor(ctx context.Context, db *ent.Client, tenantID uuid.UUID) *localCues {
	var base, c localCues
	_ = json.Unmarshal([]byte(DefaultLocalCues), &base)
	raw := svcconfig.Value(ctx, db, tenantID, LocalCuesKey)
	if raw == "" || json.Unmarshal([]byte(raw), &c) != nil {
		c = base
	}
	if c.Cues == nil {
		c.Cues = base.Cues
	}
	// The default marks always apply under the setting's own (a saved setting from before a new
	// default mark, such as the device brands of 2026-12-03, still gets it); the setting's word
	// for the same mark wins.
	marks := make(map[string]string, len(base.Marks)+len(c.Marks))
	for k, v := range base.Marks {
		marks[k] = v
	}
	for k, v := range c.Marks {
		marks[strings.ToLower(strings.TrimSpace(k))] = v
	}
	c.Marks = marks
	country := ""
	if t, err := db.Tenant.Get(ctx, tenantID); err == nil && t.Country != nil {
		country = strings.TrimSpace(*t.Country)
	}
	c.Cues = slices.DeleteFunc(slices.Clone(c.Cues), func(x localCue) bool {
		return len(x.Countries) > 0 && !slices.ContainsFunc(x.Countries, func(want string) bool { return strings.EqualFold(want, country) })
	})
	if c.Realism == "" {
		c.Realism = base.Realism
	}
	if c.Streets == nil {
		c.Streets = base.Streets
	}
	for k, st := range c.Streets {
		if strings.EqualFold(k, country) && strings.TrimSpace(st.Line) != "" {
			st := st
			c.Street = &st
		}
	}
	c.Streets = nil // only the tenant's country is sent
	if c.SceneRules == nil {
		c.SceneRules = base.SceneRules
	}
	c.SceneRules = slices.DeleteFunc(slices.Clone(c.SceneRules), func(x sceneRule) bool {
		return len(x.Countries) > 0 && !slices.ContainsFunc(x.Countries, func(want string) bool { return strings.EqualFold(want, country) })
	})
	return &c
}

// cueWords is the short writing each still of a version's storyboard carries, by scene.
func cueWords(v *ent.CreativeVersion) map[string]string {
	sb, _ := v.Metadata["storyboard"].(map[string]any)
	stills, _ := sb["stills"].([]any)
	var out map[string]string
	for _, x := range stills {
		if st, _ := x.(map[string]any); str(st["cue"]) != "" {
			if out == nil {
				out = map[string]string{}
			}
			out[str(st["scene_id"])] = str(st["cue"])
		}
	}
	return out
}
