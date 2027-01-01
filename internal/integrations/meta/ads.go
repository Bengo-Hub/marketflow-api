package meta

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Paid ads on the client's own ad account (Sprint 18). Contracts, and what is not confirmed:
// marketflow/docs/integrations/meta-paid-ads-apis.md. Every object is created PAUSED and only set
// ACTIVE after the owner's confirmation; ad money never passes through MarketFlow.

// TimezoneNairobi is Meta's timezone_id for Africa/Nairobi (TZ_AFRICA_NAIROBI).
const TimezoneNairobi = 78

// AdAccount is the health and funding view of an ad account.
type AdAccount struct {
	ID              string `json:"id"` // act_...
	AccountID       string `json:"account_id"`
	Name            string `json:"name"`
	AccountStatus   int    `json:"account_status"`
	DisableReason   int    `json:"disable_reason"`
	Currency        string `json:"currency"`
	Country         string `json:"business_country_code"`
	TimezoneName    string `json:"timezone_name"`
	AmountSpent     string `json:"amount_spent"`
	SpendCap        string `json:"spend_cap"`
	Balance         string `json:"balance"`
	IsPrepayAccount bool   `json:"is_prepay_account"`
	FundingSource   string `json:"funding_source"`
	MinDailyBudget  int64  `json:"min_daily_budget"`
	FundingDetails  *struct {
		ID     string `json:"id"`
		Type   int    `json:"type"`
		Amount string `json:"amount"`
	} `json:"funding_source_details"`
	// The business contact on the account (read only in the API: the owner edits it in Meta's
	// billing payment settings, Business info).
	BusinessName   string `json:"business_name"`
	BusinessStreet string `json:"business_street"`
	BusinessCity   string `json:"business_city"`
}

// Account status values that matter here.
const (
	AccountActive = 1
	// FundingStoredBalance is funding_source_details.type for a prepaid stored balance.
	FundingStoredBalance = 20
)

const adAccountFields = "id,account_id,name,account_status,disable_reason,currency,business_country_code,timezone_name,amount_spent,spend_cap,balance,is_prepay_account,funding_source,funding_source_details,min_daily_budget,business_name,business_street,business_city"

// Account spending limit actions (POST /act_{id} spend_cap_action, Marketing API Ad Account reference,
// read 2026-12-07). Meta allows 10 limit changes a day per account (rate limiting overview).
const (
	SpendCapReset  = "reset"  // amount_spent goes back to 0; the limit stays
	SpendCapDelete = "delete" // the account has no limit any more
)

// SetAccountSpendCap sets an ad account's spending limit. The read field spend_cap is in the
// currency's smallest unit, but the write parameter is in the standard unit (23.50 for USD 23.50),
// so units is in the smallest unit and is converted here with Offset. action, when not empty, is
// SpendCapReset or SpendCapDelete instead of a new limit.
func (c *Client) SetAccountSpendCap(ctx context.Context, token, actID, currency string, units int64, action string) error {
	form := url.Values{"access_token": {token}}
	switch action {
	case SpendCapReset, SpendCapDelete:
		form.Set("spend_cap_action", action)
	case "":
		if units <= 0 {
			return fmt.Errorf("meta spend cap: a positive limit is required")
		}
		form.Set("spend_cap", strconv.FormatFloat(float64(units)/Offset(currency), 'f', -1, 64))
	default:
		return fmt.Errorf("meta spend cap: unknown action %q", action)
	}
	var out struct {
		Success bool `json:"success"`
	}
	if err := c.postJSON(ctx, "/"+url.PathEscape(actPrefix(actID)), form, &out); err != nil {
		return fmt.Errorf("meta spend cap: %w", err)
	}
	if !out.Success {
		return fmt.Errorf("meta spend cap: Meta did not confirm the change")
	}
	return nil
}

// AdAccounts lists the ad accounts the token can use (GET /me/adaccounts).
func (c *Client) AdAccounts(ctx context.Context, token string) ([]AdAccount, error) {
	q := url.Values{"fields": {adAccountFields}, "limit": {"50"}, "access_token": {token}}
	var out struct {
		Data []AdAccount `json:"data"`
	}
	if err := c.getJSON(ctx, "/me/adaccounts?"+q.Encode(), &out); err != nil {
		return nil, fmt.Errorf("meta ad accounts: %w", err)
	}
	return out.Data, nil
}

// AdAccountHealth reads one ad account.
func (c *Client) AdAccountHealth(ctx context.Context, token, actID string) (*AdAccount, error) {
	q := url.Values{"fields": {adAccountFields}, "access_token": {token}}
	var a AdAccount
	if err := c.getJSON(ctx, "/"+url.PathEscape(actPrefix(actID))+"?"+q.Encode(), &a); err != nil {
		return nil, fmt.Errorf("meta ad account: %w", err)
	}
	return &a, nil
}

// CreateKESAdAccount makes a KES ad account in the client's own business portfolio
// (POST /{business_id}/adaccount), Nairobi time, with the client's Page as end advertiser.
func (c *Client) CreateKESAdAccount(ctx context.Context, token, businessID, name, pageID string) (string, error) {
	form := url.Values{
		"name": {name}, "currency": {"KES"}, "timezone_id": {strconv.Itoa(TimezoneNairobi)},
		"end_advertiser": {firstOr(pageID, "NONE")}, "media_agency": {"NONE"}, "partner": {"NONE"},
		"access_token": {token},
	}
	id, err := c.create(ctx, "/"+url.PathEscape(businessID)+"/adaccount", form)
	if err != nil {
		return "", fmt.Errorf("meta create ad account: %w", err)
	}
	return id, nil
}

// Business is a business portfolio the user can manage.
type Business struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// Businesses lists the user's business portfolios (GET /me/businesses, business_management).
func (c *Client) Businesses(ctx context.Context, token string) ([]Business, error) {
	q := url.Values{"fields": {"id,name"}, "limit": {"25"}, "access_token": {token}}
	var out struct {
		Data []Business `json:"data"`
	}
	if err := c.getJSON(ctx, "/me/businesses?"+q.Encode(), &out); err != nil {
		return nil, fmt.Errorf("meta businesses: %w", err)
	}
	return out.Data, nil
}

// AdSetInput is a lifetime-budget or daily-budget ad set; budgets are in the currency's minor unit.
type AdSetInput struct {
	Name           string
	CampaignID     string
	LifetimeBudget int64
	// DailyBudget, when set, replaces the lifetime budget (owner, 2026-12-08: "Per day" in the
	// Boost dialog). End is then optional: without one the ad set runs until it is paused.
	DailyBudget      int64
	Start, End       time.Time
	OptimizationGoal string // CONVERSATIONS (click to WhatsApp), LEAD_GENERATION, LINK_CLICKS
	DestinationType  string // WHATSAPP, or empty
	PageID           string
	WhatsAppNumber   string
	Countries        []string
	// Cities, when set, replace the countries: a boost for a local business reaches people near it.
	Cities         []GeoCity
	AgeMin, AgeMax int
	// AdvantageAudience sends targeting_automation.advantage_audience (1 on, 0 off); nil sends
	// nothing (Meta's own default).
	AdvantageAudience *bool
	// Interests are where an Advantage+ audience starts looking (interests.go). They are sent only
	// with Advantage+ audience on: without it they would close the ad to everybody else.
	Interests []Interest
	// DynamicCreative sends is_dynamic_creative=true: the ad set then holds one dynamic creative
	// ad (dynamic_creative.go). Meta fixes it for the ad set's life.
	DynamicCreative bool
	// PixelID and CustomEventType make the promoted object a pixel event (OFFSITE_CONVERSIONS)
	// instead of the Page.
	PixelID, CustomEventType string
	// AllAudiences answers Meta's "Customer lifecycle strategy" with "Get conversions from all
	// audiences" (ad_set_goal type 0, read 2027-01-01). Only sales ad sets take it (error 1870252), and
	// Ads Manager leaves the field open without it. The other answers leave out people who bought
	// before, which Meta can only tell with a list of buyers.
	AllAudiences bool
}

// goalRefused reports that Meta took no ad set because of its ad_set_goal (errors 1870250 to 1870299).
func goalRefused(err error) bool {
	var ge *GraphError
	return errors.As(err, &ge) && (ge.Subcode >= 1870250 && ge.Subcode < 1870300 || strings.Contains(ge.Message, "ad_set_goal"))
}

// CreateAdSet creates a PAUSED ad set. lifetime_budget always travels with end_time; daily_budget
// may have an end_time or none (Meta's ad set reference: end_time is required with a lifetime
// budget only).
func (c *Client) CreateAdSet(ctx context.Context, token, actID string, in AdSetInput) (string, error) {
	switch {
	case in.DailyBudget > 0:
		if !in.End.IsZero() && !in.End.After(in.Start) {
			return "", fmt.Errorf("meta ad set: the end time must be after the start")
		}
	case in.LifetimeBudget <= 0 || in.End.IsZero() || !in.End.After(in.Start):
		return "", fmt.Errorf("meta ad set: a lifetime budget needs a later end time")
	}
	geo := geoLocations(in.Countries, in.Cities)
	targeting := map[string]any{"geo_locations": geo}
	if in.AgeMin > 0 {
		targeting["age_min"] = in.AgeMin
	}
	if in.AgeMax > 0 {
		targeting["age_max"] = in.AgeMax
	}
	// Advantage+ audience (read 2026-12-01, marketing-api targeting-expansion/advantage-audience):
	// the flag is sent either way, since a set age without it is refused from v23. With it on, the
	// ages are suggestions: age_min 18 to 25 and age_max fixed at 65.
	if in.AdvantageAudience != nil {
		flag := 0
		if *in.AdvantageAudience {
			flag = 1
			if in.AgeMin > 25 {
				targeting["age_min"] = 25
			}
			delete(targeting, "age_max")
			if len(cleanInterests(in.Interests)) > 0 {
				targeting["flexible_spec"] = interestSpec(in.Interests)
			}
		}
		targeting["targeting_automation"] = map[string]any{"advantage_audience": flag}
	}
	promoted := map[string]any{"page_id": in.PageID}
	if in.PixelID != "" {
		promoted = map[string]any{"pixel_id": in.PixelID, "custom_event_type": in.CustomEventType}
	}
	if in.WhatsAppNumber != "" {
		promoted["whatsapp_phone_number"] = in.WhatsAppNumber
	}
	tj, _ := json.Marshal(targeting)
	pj, _ := json.Marshal(promoted)
	form := url.Values{
		"name": {in.Name}, "campaign_id": {in.CampaignID},
		"start_time":    {in.Start.UTC().Format(time.RFC3339)},
		"billing_event": {"IMPRESSIONS"}, "bid_strategy": {"LOWEST_COST_WITHOUT_CAP"},
		"optimization_goal": {in.OptimizationGoal}, "targeting": {string(tj)}, "promoted_object": {string(pj)},
		"status": {"PAUSED"}, "access_token": {token},
	}
	if in.DailyBudget > 0 {
		form.Set("daily_budget", strconv.FormatInt(in.DailyBudget, 10))
	} else {
		form.Set("lifetime_budget", strconv.FormatInt(in.LifetimeBudget, 10))
	}
	if !in.End.IsZero() {
		form.Set("end_time", in.End.UTC().Format(time.RFC3339))
	}
	if in.DestinationType != "" {
		form.Set("destination_type", in.DestinationType)
	}
	if in.DynamicCreative {
		form.Set("is_dynamic_creative", "true")
	}
	if in.AllAudiences {
		form.Set("ad_set_goal", `{"type":0}`)
	}
	path := "/" + url.PathEscape(actPrefix(actID)) + "/adsets"
	id, err := c.create(ctx, path, form)
	if in.AllAudiences && goalRefused(err) {
		// The answer is Meta's default as well, so an account that does not take it gets its ad without.
		form.Del("ad_set_goal")
		id, err = c.create(ctx, path, form)
	}
	if err != nil {
		return "", fmt.Errorf("meta ad set: %w", err)
	}
	return id, nil
}

// UploadAdVideo hands Meta the approved asset's public URL (POST /act_{id}/advideos file_url).
func (c *Client) UploadAdVideo(ctx context.Context, token, actID, fileURL, title string) (string, error) {
	form := url.Values{"file_url": {fileURL}, "title": {truncate(title, 250)}, "access_token": {token}}
	id, err := c.create(ctx, "/"+url.PathEscape(actPrefix(actID))+"/advideos", form)
	if err != nil {
		return "", fmt.Errorf("meta ad video: %w", err)
	}
	return id, nil
}

// CreativeInput is a video ad creative.
type CreativeInput struct {
	Name, PageID, InstagramUserID string
	VideoID, ThumbnailURL         string
	Message, Title                string
	// Description is the line under the headline (video_data.link_description).
	Description string
	// CTA is WHATSAPP_MESSAGE (click to WhatsApp), LEARN_MORE or SIGN_UP with Link.
	CTA, Link      string
	WelcomeMessage string
	// LeadFormID turns the CTA into an instant form (lead ads); Meta's documented link for it
	// is http://fb.me/.
	LeadFormID string
	// Features are the Advantage+ creative features opted in on this creative; nil uses
	// CreativeFeatures, an empty list none.
	Features []string
}

// CreativeFeatures are the Advantage+ creative features MarketFlow opts its new video ads in to
// (owner, 2026-11-30: free improvements on by default). Since Marketing API v22 each feature is
// opted in on its own under degrees_of_freedom_spec.creative_features_spec; Meta drops one the ad
// is not eligible for. video_auto_crop fits the video to more placements and inline_comment
// shows a relevant comment under the ad; text_optimizations is left out because it may rewrite
// the owner's reviewed words. The worker sets it from service_config ads.meta.creative_features.
var CreativeFeatures = []string{"video_auto_crop", "inline_comment"}

// otherProducts is the creative feature that shows other products of a catalog next to the ad. Meta
// may switch it on by itself since Marketing API v27, so every ad opts out unless the feature list
// names it: an ad is about the one offering it was made for.
const otherProducts = "product_extensions"

// featureSpec is the degrees_of_freedom_spec for features. An empty, non-nil list opts out of the
// default features explicitly (a business that turned Advantage+ creative off, or a plan without
// it): Meta may otherwise apply some on its own.
func featureSpec(features []string) string {
	spec := map[string]any{otherProducts: map[string]any{"enroll_status": "OPT_OUT"}}
	if features != nil && len(features) == 0 {
		for _, f := range CreativeFeatures {
			if f = strings.TrimSpace(f); f != "" {
				spec[f] = map[string]any{"enroll_status": "OPT_OUT"}
			}
		}
	}
	if features == nil {
		features = CreativeFeatures
	}
	for _, f := range features {
		if f = strings.TrimSpace(f); f != "" {
			spec[f] = map[string]any{"enroll_status": "OPT_IN"}
		}
	}
	b, _ := json.Marshal(map[string]any{"creative_features_spec": spec})
	return string(b)
}

// LeadFormInput is a Meta instant form (POST /{page_id}/leadgen_forms with a Page token).
type LeadFormInput struct {
	Name       string
	PrivacyURL string   // the advertiser's privacy policy, which Meta shows on the form
	Questions  []string // prefill question types, e.g. FULL_NAME, PHONE, EMAIL
	// AskWhatsAppConsent adds an optional Yes/No question (key WhatsAppConsentKey): only a Yes
	// lets the business follow up on WhatsApp (KDPA, opted out by default).
	AskWhatsAppConsent bool
	// FollowUpURL is where the thank-you screen's button goes (follow_up_action_url). Meta refuses
	// a form without it ("Missing field(s): FollowUpActionURL", 2026-12-07).
	FollowUpURL string
}

// WhatsAppConsentKey is the field name the consent question's answer arrives under.
const WhatsAppConsentKey = "whatsapp_consent"

// CreateLeadForm creates an instant form on the Page and returns its id.
func (c *Client) CreateLeadForm(ctx context.Context, pageToken, pageID string, in LeadFormInput) (string, error) {
	if pageToken == "" || in.PrivacyURL == "" || len(in.Questions) == 0 || !strings.HasPrefix(in.FollowUpURL, "https://") {
		return "", fmt.Errorf("meta lead form: a Page token, a privacy policy link, questions and an https link for the thank-you screen are required")
	}
	qs := make([]map[string]any, 0, len(in.Questions))
	for i, q := range in.Questions {
		qs = append(qs, map[string]any{"type": q, "key": questionKey(q, i)})
	}
	if in.AskWhatsAppConsent {
		qs = append(qs, map[string]any{"type": "CUSTOM", "key": WhatsAppConsentKey,
			"label":   "May we contact you on WhatsApp about this offer?",
			"options": []map[string]string{{"value": "Yes", "key": "yes"}, {"value": "No", "key": "no"}}})
	}
	qj, _ := json.Marshal(qs)
	pj, _ := json.Marshal(map[string]any{"url": in.PrivacyURL, "link_text": "Privacy policy"})
	form := url.Values{"name": {truncate(in.Name, 200)}, "questions": {string(qj)}, "privacy_policy": {string(pj)},
		"block_display_for_non_targeted_viewer": {"true"}, "follow_up_action_url": {in.FollowUpURL}, "access_token": {pageToken}}
	id, err := c.create(ctx, "/"+url.PathEscape(pageID)+"/leadgen_forms", form)
	if err != nil {
		return "", fmt.Errorf("meta lead form: %w", err)
	}
	return id, nil
}

// CreateAdCreative creates the creative (POST /act_{id}/adcreatives).
func (c *Client) CreateAdCreative(ctx context.Context, token, actID string, in CreativeInput) (string, error) {
	cta := map[string]any{"type": in.CTA}
	if in.CTA == "WHATSAPP_MESSAGE" {
		cta["value"] = map[string]any{"app_destination": "WHATSAPP"}
	} else if in.LeadFormID != "" {
		cta["value"] = map[string]any{"link": "http://fb.me/", "lead_gen_form_id": in.LeadFormID}
	} else if in.Link != "" {
		cta["value"] = map[string]any{"link": in.Link}
	}
	video := map[string]any{"video_id": in.VideoID, "message": in.Message, "title": in.Title, "call_to_action": cta}
	if d := strings.TrimSpace(in.Description); d != "" {
		video["link_description"] = d
	}
	if in.ThumbnailURL != "" {
		video["image_url"] = in.ThumbnailURL
	}
	spec := map[string]any{"page_id": in.PageID, "video_data": video}
	if in.InstagramUserID != "" {
		spec["instagram_user_id"] = in.InstagramUserID
	}
	if in.WelcomeMessage != "" {
		spec["page_welcome_message"] = in.WelcomeMessage
	}
	sj, _ := json.Marshal(spec)
	form := url.Values{"name": {in.Name}, "object_story_spec": {string(sj)}, "access_token": {token}}
	if dof := featureSpec(in.Features); dof != "" {
		form.Set("degrees_of_freedom_spec", dof)
	}
	id, err := c.create(ctx, "/"+url.PathEscape(actPrefix(actID))+"/adcreatives", form)
	if err != nil {
		return "", fmt.Errorf("meta ad creative: %w", err)
	}
	return id, nil
}

// CreateAd creates a PAUSED ad; Meta reviews it whatever its status.
func (c *Client) CreateAd(ctx context.Context, token, actID, name, adSetID, creativeID string) (string, error) {
	cj, _ := json.Marshal(map[string]string{"creative_id": creativeID})
	form := url.Values{"name": {name}, "adset_id": {adSetID}, "creative": {string(cj)}, "status": {"PAUSED"}, "access_token": {token}}
	id, err := c.create(ctx, "/"+url.PathEscape(actPrefix(actID))+"/ads", form)
	if err != nil {
		return "", fmt.Errorf("meta ad: %w", err)
	}
	return id, nil
}

// TestAd asks Meta whether it would take an ad, and makes none: execution_options validate_only runs
// the checks of a create and answers {"success": true} (Marketing API v27, Ad, creating, read
// 2026-12-30). The error is the one a real create would give.
func (c *Client) TestAd(ctx context.Context, token, actID, adSetID, creativeID string) error {
	cj, _ := json.Marshal(map[string]string{"creative_id": creativeID})
	form := url.Values{"name": {"MarketFlow test, never made"}, "adset_id": {adSetID}, "creative": {string(cj)}, "status": {"PAUSED"},
		"execution_options": {`["validate_only"]`}, "access_token": {token}}
	var raw json.RawMessage
	if err := c.postJSON(ctx, "/"+url.PathEscape(actPrefix(actID))+"/ads", form, &raw); err != nil {
		return fmt.Errorf("meta test ad: %w", err)
	}
	var out struct {
		Success bool `json:"success"`
	}
	if json.Unmarshal(raw, &out) == nil && out.Success {
		return nil
	}
	if err := answerErr(http.StatusOK, raw); err != nil {
		return fmt.Errorf("meta test ad: %w", err)
	}
	return fmt.Errorf("meta test ad: Meta answered: %s", truncate(string(raw), 300))
}

// FindAd is the id of the ad with this name in an ad set, "" when it holds none (GET
// /{ad_set_id}/ads, which leaves out deleted and archived ads).
func (c *Client) FindAd(ctx context.Context, token, adSetID, name string) (string, error) {
	q := url.Values{"fields": {"id,name"}, "limit": {"100"}, "access_token": {token}}
	var out struct {
		Data []struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"data"`
	}
	if err := c.getJSON(ctx, "/"+url.PathEscape(adSetID)+"/ads?"+q.Encode(), &out); err != nil {
		return "", fmt.Errorf("meta ads of the ad set: %w", err)
	}
	for _, a := range out.Data {
		if strings.TrimSpace(a.Name) == strings.TrimSpace(name) {
			return a.ID, nil
		}
	}
	return "", nil
}

// SetStatus sets ACTIVE or PAUSED on a campaign, ad set or ad (POST /{id} status=).
func (c *Client) SetStatus(ctx context.Context, token, objectID, status string) error {
	if status != "ACTIVE" && status != "PAUSED" {
		return fmt.Errorf("meta status: %q is not ACTIVE or PAUSED", status)
	}
	var raw json.RawMessage
	err := c.postJSON(ctx, "/"+url.PathEscape(objectID), url.Values{"status": {status}, "access_token": {token}}, &raw)
	if err == nil {
		err = refusedQuietly(raw)
	}
	if err != nil {
		return fmt.Errorf("meta status: %w", err)
	}
	return nil
}

// AdReview is an ad's delivery and review state.
type AdReview struct {
	EffectiveStatus string         `json:"effective_status"`
	Feedback        ReviewFeedback `json:"ad_review_feedback"`
	// Issues are Meta's reasons for WITH_ISSUES (Marketing API, Adgroup Issues Info, read 2027-01-01):
	// of the ad itself, or of its ad set or campaign.
	Issues []AdIssue `json:"issues_info"`
}

// AdIssue is one thing that stops an ad, in Meta's words.
type AdIssue struct {
	Code    int    `json:"error_code"`
	Summary string `json:"error_summary"`
	Message string `json:"error_message"`
	Level   string `json:"level"` // AD, AD_SET or CAMPAIGN
}

// String is the issue as Meta words it: the summary and, when it says more, the message.
func (i AdIssue) String() string {
	s, m := strings.TrimSpace(i.Summary), strings.TrimSpace(i.Message)
	switch {
	case s == "" || strings.HasPrefix(m, s):
		return m
	case m == "":
		return s
	}
	return strings.TrimRight(s, ".") + ". " + m
}

// Why is Meta's reasons for not running the ad: those of its review and the issues it names.
func (r AdReview) Why() []string {
	out := r.Reasons()
	for _, i := range r.Issues {
		if s := i.String(); s != "" && !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	return out
}

// ReviewFeedback is why Meta refused an ad, in its own words. Meta sends an object: global, a map of
// a policy's name to its text, and placement_specific, the same by platform (Marketing API v27,
// Adgroup Review Feedback, read 2026-12-31). Every text in it is taken, at any depth: until that day
// a level more was expected, so the whole answer for a refused ad failed to read.
type ReviewFeedback []string

func (f *ReviewFeedback) UnmarshalJSON(b []byte) error {
	var v any
	if err := json.Unmarshal(b, &v); err != nil {
		return err
	}
	*f = nil
	var walk func(v any)
	walk = func(v any) {
		switch x := v.(type) {
		case string:
			if x = strings.TrimSpace(x); x != "" && !slices.Contains(*f, x) {
				*f = append(*f, x)
			}
		case []any:
			for _, e := range x {
				walk(e)
			}
		case map[string]any:
			for _, k := range slices.Sorted(maps.Keys(x)) {
				walk(x[k])
			}
		}
	}
	walk(v)
	return nil
}

// Reasons are Meta's words for the owner.
func (r AdReview) Reasons() []string { return slices.Clone(r.Feedback) }

// GetAdReview reads an ad's effective status and why Meta does not run it.
func (c *Client) GetAdReview(ctx context.Context, token, adID string) (*AdReview, error) {
	q := url.Values{"fields": {"effective_status,ad_review_feedback,issues_info"}, "locale": {answerLocale}, "access_token": {token}}
	var r AdReview
	if err := c.getJSON(ctx, "/"+url.PathEscape(adID)+"?"+q.Encode(), &r); err != nil {
		return nil, fmt.Errorf("meta ad review: %w", err)
	}
	return &r, nil
}

func (c *Client) getJSON(ctx context.Context, path string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/"+c.version+path, nil)
	if err != nil {
		return err
	}
	resp, err := c.do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err := answerErr(resp.StatusCode, b); err != nil {
		return err
	}
	return json.Unmarshal(b, out)
}

func (c *Client) postJSON(ctx context.Context, path string, form url.Values, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/"+c.version+path, strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := c.do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err := answerErr(resp.StatusCode, b); err != nil {
		return err
	}
	return json.Unmarshal(b, out)
}

// create posts a form that makes an object and returns its id. Meta can answer a create with success
// and no id (a boost's ad, 2026-12-28: the launch then asked for the review of an ad that had no id
// and gave up without a reason). That is an error here, and it carries Meta's own answer.
func (c *Client) create(ctx context.Context, path string, form url.Values) (string, error) {
	var raw json.RawMessage
	if err := c.postJSON(ctx, path, form, &raw); err != nil {
		return "", err
	}
	return madeID(raw)
}

// madeID reads the id out of the answer to a create.
func madeID(raw []byte) (string, error) {
	var out struct {
		ID string `json:"id"`
	}
	if json.Unmarshal(raw, &out) == nil && out.ID != "" {
		return out.ID, nil
	}
	if err := answerErr(http.StatusOK, raw); err != nil {
		return "", err
	}
	return "", fmt.Errorf("Meta gave no id for it and answered: %s", truncate(string(raw), 300)) //nolint:staticcheck // shown to the owner
}

// GraphError is a Graph API error; Code lets callers react (613 and 80004 are rate limits). Message is
// Meta's text for developers with its text for people behind it; Title, ForPeople and TraceID are kept
// apart so the owner can read, and hand to Meta's support, exactly what Meta answered.
type GraphError struct {
	Status    int
	Code      int
	Subcode   int
	Message   string
	Title     string // error_user_title
	ForPeople string // error_user_msg
	TraceID   string // fbtrace_id, which Meta's support asks for; it expires soon
}

func (e *GraphError) Error() string {
	return fmt.Sprintf("%d (code %d): %s", e.Status, e.Code, e.Message)
}

// RateLimited reports Meta's ads rate limit errors.
func (e *GraphError) RateLimited() bool { return e.Code == 613 || e.Code == 80004 || e.Code == 17 }

// Retryable says the same request may work later: a server fault or a rate limit (codes 1, 2 and 4 are
// Meta's unknown error, service unavailable and too many calls of the app).
func (e *GraphError) Retryable() bool {
	return e.Status >= http.StatusInternalServerError || e.Status == http.StatusTooManyRequests ||
		e.RateLimited() || e.Code == 1 || e.Code == 2 || e.Code == 4
}

// NeedsPerson reports that Facebook waits for the account's owner to act on Facebook itself: code 31,
// "This request requires the user to take a pending action", which it sent when it suspected somebody
// else was using the ad account (2026-12-28). Every change is refused until then, so trying again
// gives the same answer.
func (e *GraphError) NeedsPerson() bool { return e.Code == 31 }

// NeedsPerson is GraphError.NeedsPerson for any error.
func NeedsPerson(err error) bool {
	var ge *GraphError
	return errors.As(err, &ge) && ge.NeedsPerson()
}

// AnswerError is answerErr for the callers that talk to the Graph API themselves.
func AnswerError(status int, body []byte) error { return answerErr(status, body) }

// answerErr is the error in Meta's answer, nil without one. Meta also sends errors with a success
// status: on 2026-12-28 code 31 came back as HTTP 200 to deletes and to an ad's creation, and both
// were read as done.
func answerErr(status int, b []byte) error {
	if status >= http.StatusMultipleChoices {
		return graphErr(status, b)
	}
	var ge *GraphError
	if errors.As(graphErr(status, b), &ge) && ge.Code != 0 {
		return ge
	}
	return nil
}

func graphErr(status int, b []byte) error {
	var ge struct {
		Error struct {
			Message   string `json:"message"`
			Code      int    `json:"code"`
			Subcode   int    `json:"error_subcode"`
			UserTitle string `json:"error_user_title"`
			UserMsg   string `json:"error_user_msg"`
			TraceID   string `json:"fbtrace_id"`
		} `json:"error"`
	}
	if json.Unmarshal(b, &ge) == nil && ge.Error.Message != "" {
		// "Invalid parameter" alone says nothing: Meta puts the reason in its message for people.
		msg := ge.Error.Message
		if why := firstOr(strings.TrimSpace(ge.Error.UserMsg), strings.TrimSpace(ge.Error.UserTitle)); why != "" && !strings.Contains(msg, why) {
			msg += ": " + truncate(why, 600)
		}
		return &GraphError{Status: status, Code: ge.Error.Code, Subcode: ge.Error.Subcode, Message: msg,
			Title: strings.TrimSpace(ge.Error.UserTitle), ForPeople: truncate(strings.TrimSpace(ge.Error.UserMsg), 1000), TraceID: ge.Error.TraceID}
	}
	return &GraphError{Status: status, Message: truncate(string(b), 200)}
}

func actPrefix(id string) string { return "act_" + strings.TrimPrefix(id, "act_") }

func firstOr(v, def string) string {
	if v == "" {
		return def
	}
	return v
}

// SetPageWebsite sets a Facebook Page's website (POST /{page-id} website=..., a Page token with
// pages_manage_metadata), so "Link on our Page" leads somewhere (owner, 2026-11-30).
func (c *Client) SetPageWebsite(ctx context.Context, pageToken, pageID, website string) error {
	if pageToken == "" || pageID == "" || !strings.HasPrefix(website, "https://") {
		return fmt.Errorf("meta page website: a Page token, the Page and an https link are required")
	}
	var out struct {
		Success bool `json:"success"`
	}
	if err := c.postJSON(ctx, "/"+url.PathEscape(pageID), url.Values{"website": {website}, "access_token": {pageToken}}, &out); err != nil {
		return fmt.Errorf("meta page website: %w", err)
	}
	if !out.Success {
		return fmt.Errorf("meta page website: Meta did not confirm the change")
	}
	return nil
}
