package presence

import (
	"strings"
	"unicode"

	"github.com/bengobox/marketflow-api/internal/platform/actionlink"
)

// Capability rows, checked on each platform's own reference on 2026-12-08:
//   - Facebook Page (Graph v27.0 Page reference, Updating): about, description, website, phone,
//     hours with a Page token. Push.
//   - YouTube channel (channels.update): brandingSettings.channel description and keywords; the
//     whole part is overwritten, so it is read first and sent back whole; no links field. Push.
//   - Business Profile (Business Information locations.patch, through ordering's whitelisted
//     PATCH): description (750), hours, primary phone, website. Push.
//   - Instagram (IG User reference): biography and website are read only ("This operation is not
//     supported"). Guide.
//   - TikTok (Display API user info): bio_description and profile_deep_link are read only, no
//     update endpoint. Guide.

// Platforms of the presence work.
const (
	Facebook        = "facebook"
	YouTube         = "youtube"
	BusinessProfile = "google_business"
	Instagram       = "instagram"
	TikTok          = "tiktok"
)

// Modes.
const (
	ModePush  = "push"
	ModeGuide = "guide"
)

// FieldCap is one field a platform shows: where its value comes from and its limit.
type FieldCap struct {
	Key   string `json:"key"`
	Label string `json:"label"`
	From  string `json:"from"` // bio_short, bio_medium, bio_long, link, phone, hours, keywords
	Limit int    `json:"limit,omitempty"`
}

// Capability is one platform's row.
type Capability struct {
	Platform string     `json:"platform"`
	Label    string     `json:"label"`
	Mode     string     `json:"mode"`
	Fields   []FieldCap `json:"fields"`
	Note     string     `json:"note"`
	DocURL   string     `json:"doc_url"`
	Checked  string     `json:"checked"`
}

const checked = "2026-12-08"

// Capabilities are the rows, in the order the page shows them.
var Capabilities = []Capability{
	{Platform: Facebook, Label: "Facebook Page", Mode: ModePush, Checked: checked,
		DocURL: "https://developers.facebook.com/docs/graph-api/reference/page/",
		Note:   "Changed with the Page's own token. Hours take at most two ranges a day.",
		Fields: []FieldCap{{"about", "Description", "bio_short", 100}, {"description", "Additional information", "bio_long", 0},
			{"website", "Website", "link", 0}, {"phone", "Phone", "phone", 0}, {"hours", "Hours", "hours", 0}}},
	{Platform: YouTube, Label: "YouTube channel", Mode: ModePush, Checked: checked,
		DocURL: "https://developers.google.com/youtube/v3/docs/channels/update",
		Note:   "Description and keywords only; YouTube has no API for channel links, so add the link in YouTube Studio.",
		Fields: []FieldCap{{"description", "Description", "bio_long", 1000}, {"keywords", "Keywords", "keywords", 500}}},
	{Platform: BusinessProfile, Label: "Google Business Profile", Mode: ModePush, Checked: checked,
		DocURL: "https://developers.google.com/my-business/reference/businessinformation/rest/v1/accounts.locations",
		Note:   "Through the Business Profile connection in ordering, which keeps the token.",
		Fields: []FieldCap{{"description", "Description", "bio_long", 750}, {"phone", "Phone", "phone", 0},
			{"website", "Website", "link", 0}, {"hours", "Hours", "hours", 0}}},
	{Platform: Instagram, Label: "Instagram", Mode: ModeGuide, Checked: checked,
		DocURL: "https://developers.facebook.com/docs/instagram-platform/instagram-graph-api/reference/ig-user",
		Note:   "Instagram's API cannot change a bio or website. Paste these in the Instagram app: Edit profile.",
		Fields: []FieldCap{{"bio", "Bio", "bio_medium", 150}, {"website", "Website", "link", 0}}},
	{Platform: TikTok, Label: "TikTok", Mode: ModeGuide, Checked: checked,
		DocURL: "https://developers.tiktok.com/doc/tiktok-api-v2-get-user-info",
		Note:   "TikTok's API only reads a profile. Paste these in the TikTok app: Edit profile. TikTok shows a website only on the accounts it allows.",
		Fields: []FieldCap{{"bio", "Bio", "bio_short", 80}, {"website", "Website", "link", 0}}},
}

// CapabilityOf is the platform's row; ok is false for an unknown platform.
func CapabilityOf(platform string) (Capability, bool) {
	for _, c := range Capabilities {
		if c.Platform == platform {
			return c, true
		}
	}
	return Capability{}, false
}

// Want is what the profile wants the platform to show. A field the profile has no value for is
// left out, so a push never blanks a platform's field.
func Want(platform string, p Profile) Desired {
	d := Desired{Values: map[string]string{}, Raw: map[string]string{}, Hours: p.hours}
	c, ok := CapabilityOf(platform)
	if !ok {
		return d
	}
	for _, f := range c.Fields {
		v := ""
		switch f.From {
		case "bio_short":
			v = p.Bios.Text(Short)
		case "bio_medium":
			v = p.Bios.Text(Medium)
		case "bio_long":
			v = p.Bios.Text(Long)
		case "link":
			v = p.MainLink.URL
		case "phone":
			v = p.Phone.Value
		case "hours":
			v = p.Hours.Value
		case "keywords":
			v = Keywords(p.Categories)
		}
		raw := strings.TrimSpace(v)
		if n := Normal(f.Key, v); n != "" && (f.Limit == 0 || len([]rune(raw)) <= f.Limit) {
			d.Values[f.Key], d.Raw[f.Key] = n, raw
		}
	}
	return d
}

// Keywords is YouTube's keyword string: space separated, a phrase of several words in quotes.
func Keywords(cats []string) string {
	out := make([]string, 0, len(cats))
	for _, c := range cats {
		if c = strings.TrimSpace(c); c == "" {
			continue
		}
		if strings.ContainsRune(c, ' ') {
			c = `"` + strings.ReplaceAll(c, `"`, "") + `"`
		}
		out = append(out, c)
	}
	return strings.Join(out, " ")
}

// Normal is a field's value in the form the drift check compares: words with single spaces, an
// https link without a trailing slash, a phone as its digits.
func Normal(field, v string) string {
	v = strings.Join(strings.Fields(v), " ")
	switch field {
	case "website":
		return strings.TrimSuffix(actionlink.Web(v), "/")
	case "phone":
		return strings.Map(func(r rune) rune {
			if unicode.IsDigit(r) {
				return r
			}
			return -1
		}, v)
	}
	return v
}

// Same reports whether two normal values match. Phones match on their last nine digits, so a
// local 0712... equals +254 712....
func Same(field, a, b string) bool {
	if field == "phone" && len(a) >= 9 && len(b) >= 9 {
		return a[len(a)-9:] == b[len(b)-9:]
	}
	if field == "keywords" {
		return strings.EqualFold(a, b)
	}
	return a == b
}
