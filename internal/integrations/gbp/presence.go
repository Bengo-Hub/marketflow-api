package gbp

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Presence routes (growth plan Phase 7, ordering e1edba1): the location's public details, posts,
// photos, performance and monthly search terms. Ordering owns the token and builds Google's
// update masks; MarketFlow sends only what it wants changed. Shapes follow ordering's structs
// (internal/modules/googlebusiness client_presence.go and service_presence.go).

// TimeOfDay is Google's time of day.
type TimeOfDay struct {
	Hours   int `json:"hours,omitempty"`
	Minutes int `json:"minutes,omitempty"`
}

// TimePeriod is one opening range.
type TimePeriod struct {
	OpenDay   string    `json:"openDay"` // MONDAY ... SUNDAY
	OpenTime  TimeOfDay `json:"openTime"`
	CloseDay  string    `json:"closeDay"`
	CloseTime TimeOfDay `json:"closeTime"`
}

// Location is the profile's public details as Google holds them.
type Location struct {
	Name    string `json:"name"`
	Title   string `json:"title"`
	Profile struct {
		Description string `json:"description"`
	} `json:"profile"`
	RegularHours struct {
		Periods []TimePeriod `json:"periods"`
	} `json:"regularHours"`
	PhoneNumbers struct {
		PrimaryPhone     string   `json:"primaryPhone"`
		AdditionalPhones []string `json:"additionalPhones"`
	} `json:"phoneNumbers"`
	WebsiteURI   string `json:"websiteUri"`
	SpecialHours struct {
		Periods []SpecialPeriod `json:"specialHourPeriods"`
	} `json:"specialHours"`
	Categories struct {
		Primary struct {
			DisplayName string `json:"displayName"`
		} `json:"primaryCategory"`
	} `json:"categories"`
	ServiceItems []ServiceItem `json:"serviceItems"`
	Metadata     struct {
		PlaceID              string `json:"placeId"`
		MapsURI              string `json:"mapsUri"`
		NewReviewURI         string `json:"newReviewUri"`
		HasGoogleUpdated     bool   `json:"hasGoogleUpdated"`     // Google changed something itself
		HasPendingEdits      bool   `json:"hasPendingEdits"`      // an edit is still under review
		CanModifyServiceList bool   `json:"canModifyServiceList"` // services may be set
		HasVoiceOfMerchant   bool   `json:"hasVoiceOfMerchant"`   // verified and in good standing
	} `json:"metadata"`
}

// SpecialPeriod is a date whose hours differ from the week's; only its date is read here.
type SpecialPeriod struct {
	StartDate struct {
		Year  int `json:"year"`
		Month int `json:"month"`
		Day   int `json:"day"`
	} `json:"startDate"`
	Closed bool `json:"closed"`
}

// ServiceItem is a service on the profile: one of Google's types or the business's own words.
type ServiceItem struct {
	Structured *struct {
		ServiceTypeID string `json:"serviceTypeId"`
	} `json:"structuredServiceItem"`
	FreeForm *struct {
		Label struct {
			DisplayName string `json:"displayName"`
		} `json:"label"`
	} `json:"freeFormServiceItem"`
}

// SpecialDay sets one date's hours: closed, or open from Open to Close ("HH:MM").
type SpecialDay struct {
	Date   string `json:"date"` // YYYY-MM-DD
	Closed bool   `json:"closed"`
	Open   string `json:"open,omitempty"`
	Close  string `json:"close,omitempty"`
}

// ServiceInput is a service to add.
type ServiceInput struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

// LocationUpdate changes only the fields that are set. Description is at most 750 characters
// and the website must be https. Special hours and services are added to what the profile has.
type LocationUpdate struct {
	Description  *string        `json:"description,omitempty"`
	RegularHours []TimePeriod   `json:"regular_hours,omitempty"`
	PrimaryPhone *string        `json:"primary_phone,omitempty"`
	WebsiteURI   *string        `json:"website_uri,omitempty"`
	SpecialHours []SpecialDay   `json:"special_hours,omitempty"`
	Services     []ServiceInput `json:"services,omitempty"`
}

// PostCTA is a post's button.
type PostCTA struct {
	ActionType string `json:"action_type"` // BOOK, ORDER, SHOP, LEARN_MORE, SIGN_UP, CALL
	URL        string `json:"url,omitempty"`
}

// PostOffer is an OFFER post's details.
type PostOffer struct {
	Coupon    string `json:"coupon,omitempty"`
	RedeemURL string `json:"redeem_url,omitempty"`
	Terms     string `json:"terms,omitempty"`
}

// PostEvent is the dates an OFFER or EVENT post runs: YYYY-MM-DD or RFC 3339.
type PostEvent struct {
	Title string `json:"title"`
	Start string `json:"start"`
	End   string `json:"end"`
}

// PostInput is a new post. Google refuses product posts through the API, and ignores a button
// on an OFFER.
type PostInput struct {
	TopicType string     `json:"topic_type"` // STANDARD, OFFER, EVENT
	Summary   string     `json:"summary"`    // at most 1500 characters
	MediaURL  string     `json:"media_url,omitempty"`
	CTA       *PostCTA   `json:"cta,omitempty"`
	Offer     *PostOffer `json:"offer,omitempty"`
	Event     *PostEvent `json:"event,omitempty"`
}

// Post is a post as Google returns it.
type Post struct {
	Name         string `json:"name"`
	TopicType    string `json:"topicType"`
	Summary      string `json:"summary"`
	CallToAction *struct {
		ActionType string `json:"actionType"`
		URL        string `json:"url"`
	} `json:"callToAction"`
	SearchURL  string `json:"searchUrl"`
	State      string `json:"state"`
	CreateTime string `json:"createTime"`
}

// ID is the last part of the post's name, the id DeletePost takes.
func (p Post) ID() string { return p.Name[strings.LastIndex(p.Name, "/")+1:] }

// PostPage is one page of posts.
type PostPage struct {
	LocalPosts    []Post `json:"localPosts"`
	NextPageToken string `json:"nextPageToken"`
}

// Photo is a photo on the profile.
type Photo struct {
	Name                string `json:"name"`
	MediaFormat         string `json:"mediaFormat"`
	GoogleURL           string `json:"googleUrl"`
	LocationAssociation struct {
		Category string `json:"category"`
	} `json:"locationAssociation"`
}

// DayValue is one day's count; Google leaves out days with 0.
type DayValue struct {
	Date  string `json:"date"`
	Value int64  `json:"value"`
}

// Performance is daily counts per metric (CALL_CLICKS, WEBSITE_CLICKS, ...).
type Performance struct {
	From    string                `json:"from"`
	To      string                `json:"to"`
	Metrics map[string][]DayValue `json:"metrics"`
}

// Keyword is one monthly search term. Below means Google only says the count is under Value.
type Keyword struct {
	Keyword string `json:"keyword"`
	Value   int64  `json:"value"`
	Below   bool   `json:"below_threshold"`
}

// KeywordPage is one page of search terms.
type KeywordPage struct {
	Keywords      []Keyword `json:"keywords"`
	NextPageToken string    `json:"next_page_token"`
}

func (c Client) path(tenant, rest string) string {
	return "/api/v1/s2s/" + url.PathEscape(tenant) + "/google" + rest
}

// Location reads the profile's public details.
func (c Client) Location(ctx context.Context, tenant string) (Location, error) {
	var out Location
	err := c.do(ctx, http.MethodGet, c.path(tenant, "/location"), nil, &out)
	return out, err
}

// UpdateLocation changes the set fields and returns the profile as Google now holds it.
func (c Client) UpdateLocation(ctx context.Context, tenant string, in LocationUpdate) (Location, error) {
	var out Location
	err := c.do(ctx, http.MethodPatch, c.path(tenant, "/location"), in, &out)
	return out, err
}

// CreatePost publishes a post.
func (c Client) CreatePost(ctx context.Context, tenant string, in PostInput) (Post, error) {
	var out Post
	err := c.do(ctx, http.MethodPost, c.path(tenant, "/posts"), in, &out)
	return out, err
}

// Posts reads one page of posts.
func (c Client) Posts(ctx context.Context, tenant, pageToken string) (PostPage, error) {
	p := c.path(tenant, "/posts")
	if pageToken != "" {
		p += "?" + url.Values{"page_token": {pageToken}}.Encode()
	}
	var out PostPage
	err := c.do(ctx, http.MethodGet, p, nil, &out)
	return out, err
}

// DeletePost removes a post by its id (Post.ID).
func (c Client) DeletePost(ctx context.Context, tenant, postID string) error {
	return c.do(ctx, http.MethodDelete, c.path(tenant, "/posts/"+url.PathEscape(postID)), nil, nil)
}

// AddPhoto adds a photo from a public https link. Category defaults to ADDITIONAL; Google needs
// at least 250 px on the short side and 10 KB, except for PROFILE and COVER.
func (c Client) AddPhoto(ctx context.Context, tenant, sourceURL, category, description string) (Photo, error) {
	var out Photo
	err := c.do(ctx, http.MethodPost, c.path(tenant, "/photos"),
		map[string]string{"source_url": sourceURL, "category": category, "description": description}, &out)
	return out, err
}

// PhotoCount is how many photos and videos the profile has.
func (c Client) PhotoCount(ctx context.Context, tenant string) (int, error) {
	var out struct {
		Items []Photo `json:"mediaItems"`
		Total int     `json:"totalMediaItemCount"`
	}
	err := c.do(ctx, http.MethodGet, c.path(tenant, "/photos"), nil, &out)
	return max(out.Total, len(out.Items)), err
}

// Performance reads daily counts for from..to (at most 180 days; zero dates are ordering's
// default of the last 28) and the given metrics (none: ordering's default set).
func (c Client) Performance(ctx context.Context, tenant string, from, to time.Time, metrics ...string) (Performance, error) {
	q := url.Values{}
	if !from.IsZero() {
		q.Set("from", from.Format(time.DateOnly))
	}
	if !to.IsZero() {
		q.Set("to", to.Format(time.DateOnly))
	}
	if len(metrics) > 0 {
		q.Set("metrics", strings.Join(metrics, ","))
	}
	p := c.path(tenant, "/performance")
	if len(q) > 0 {
		p += "?" + q.Encode()
	}
	var out Performance
	err := c.do(ctx, http.MethodGet, p, nil, &out)
	return out, err
}

// Keywords reads one page of the monthly search terms for the months of from..to.
func (c Client) Keywords(ctx context.Context, tenant string, from, to time.Time, pageToken string) (KeywordPage, error) {
	q := url.Values{}
	if !from.IsZero() {
		q.Set("from", from.Format(time.DateOnly))
	}
	if !to.IsZero() {
		q.Set("to", to.Format(time.DateOnly))
	}
	if pageToken != "" {
		q.Set("page_token", pageToken)
	}
	p := c.path(tenant, "/keywords")
	if len(q) > 0 {
		p += "?" + q.Encode()
	}
	var out KeywordPage
	err := c.do(ctx, http.MethodGet, p, nil, &out)
	return out, err
}
