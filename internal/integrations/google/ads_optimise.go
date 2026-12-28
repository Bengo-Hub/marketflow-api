package google

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"
)

// The calls the auto-optimiser uses (owner, 2026-11-30: free improvements apply on their own and
// can be undone; anything that changes spend waits for approval). Read 2026-11-30:
//   - asset group links: AssetGroupAssetOperation create and remove (googleAds:mutate);
//   - Campaign.asset_automation_settings (TEXT_ASSET_AUTOMATION,
//     FINAL_URL_EXPANSION_TEXT_ASSET_AUTOMATION, GENERATE_ENHANCED_YOUTUBE_VIDEOS,
//     GENERATE_IMAGE_ENHANCEMENT; developers.google.com/google-ads/api/docs/assets/asset-automation-settings);
//   - RecommendationService ApplyRecommendation and DismissRecommendation.

// AddGroupAssetsLinked is AddGroupAssets that returns the asset group asset links it made, so the
// change can be undone (RemoveGroupAssets).
func (a Ads) AddGroupAssetsLinked(ctx context.Context, customerID, groupID string, add []GroupAsset) ([]string, error) {
	cid := CustomerDigits(customerID)
	var assets, links []map[string]any
	for i, x := range add {
		rn := "customers/" + cid + "/assets/" + strconv.Itoa(-1-i)
		c := map[string]any{"resourceName": rn}
		switch {
		case len(x.Image) > 0:
			c["name"], c["type"], c["imageAsset"] = x.Name, "IMAGE", map[string]any{"data": x.Image}
		case x.YouTubeID != "":
			c["youtubeVideoAsset"] = map[string]any{"youtubeVideoId": x.YouTubeID}
		default:
			c["textAsset"] = map[string]any{"text": x.Text}
		}
		assets = append(assets, map[string]any{"assetOperation": map[string]any{"create": c}})
		links = append(links, map[string]any{"assetGroupAssetOperation": map[string]any{"create": map[string]any{
			"assetGroup": "customers/" + cid + "/assetGroups/" + groupID, "asset": rn, "fieldType": x.FieldType}}})
	}
	var out struct {
		Responses []struct {
			Link *struct {
				ResourceName string `json:"resourceName"`
			} `json:"assetGroupAssetResult"`
		} `json:"mutateOperationResponses"`
	}
	if err := a.do(ctx, http.MethodPost, "/customers/"+cid+"/googleAds:mutate", map[string]any{"mutateOperations": append(assets, links...)}, &out); err != nil {
		return nil, err
	}
	var names []string
	for _, r := range out.Responses {
		if r.Link != nil && r.Link.ResourceName != "" {
			names = append(names, r.Link.ResourceName)
		}
	}
	return names, nil
}

// RemoveGroupAssets takes asset group asset links out (the assets stay in the account's library).
func (a Ads) RemoveGroupAssets(ctx context.Context, customerID string, links []string) error {
	return a.removeAll(ctx, customerID, "assetGroupAssets", links)
}

// RemoveCampaignAssets takes campaign asset links out.
func (a Ads) RemoveCampaignAssets(ctx context.Context, customerID string, links []string) error {
	return a.removeAll(ctx, customerID, "campaignAssets", links)
}

func (a Ads) removeAll(ctx context.Context, customerID, collection string, links []string) error {
	if len(links) == 0 {
		return nil
	}
	ops := make([]map[string]any, 0, len(links))
	for _, l := range links {
		if !strings.HasPrefix(l, "customers/"+CustomerDigits(customerID)+"/") {
			return fmt.Errorf("google ads: %q is not in this account", l)
		}
		ops = append(ops, map[string]any{"remove": l})
	}
	_, err := a.mutate(ctx, customerID, collection, ops)
	return err
}

// AutomationSetting is one asset automation type and its status (OPTED_IN or OPTED_OUT).
type AutomationSetting struct {
	Type   string `json:"type"`
	Status string `json:"status"`
}

// CampaignAutomation is a running Performance Max campaign's asset automation settings.
type CampaignAutomation struct {
	ID, Name string
	Settings []AutomationSetting
}

// AutomationSettings reads the enabled Performance Max campaigns' asset automation settings.
func (a Ads) AutomationSettings(ctx context.Context, customerID string) ([]CampaignAutomation, error) {
	rows, err := a.search(ctx, customerID, "SELECT campaign.id, campaign.name, campaign.asset_automation_settings FROM campaign "+
		"WHERE campaign.advertising_channel_type = 'PERFORMANCE_MAX' AND campaign.status = 'ENABLED' LIMIT 50")
	if err != nil {
		return nil, err
	}
	var out []CampaignAutomation
	for _, r := range rows {
		c := obj(r, "campaign")
		ca := CampaignAutomation{ID: idText(c["id"]), Name: text(c, "name")}
		if list, ok := c["assetAutomationSettings"].([]any); ok {
			for _, x := range list {
				if m, ok := x.(map[string]any); ok {
					ca.Settings = append(ca.Settings, AutomationSetting{Type: text(m, "assetAutomationType"), Status: text(m, "assetAutomationStatus")})
				}
			}
		}
		out = append(out, ca)
	}
	return out, nil
}

// SetAutomation writes the settings given for a campaign (only those types; Google keeps the rest).
func (a Ads) SetAutomation(ctx context.Context, customerID, campaignID string, settings []AutomationSetting) error {
	if !digitsOnly.MatchString(campaignID) || len(settings) == 0 {
		return fmt.Errorf("google ads: nothing to set on campaign %q", campaignID)
	}
	list := make([]map[string]any, 0, len(settings))
	for _, s := range settings {
		list = append(list, map[string]any{"assetAutomationType": s.Type, "assetAutomationStatus": s.Status})
	}
	_, err := a.mutate(ctx, customerID, "campaigns", []map[string]any{{"updateMask": "asset_automation_settings",
		"update": map[string]any{"resourceName": "customers/" + CustomerDigits(customerID) + "/campaigns/" + campaignID, "assetAutomationSettings": list}}})
	return err
}

// Recommendation is one open Google recommendation. The fields after CampaignID come from the
// optional details read (RecommendationDetails).
type Recommendation struct {
	ResourceName, Type, CampaignID string
	AdGroupID                      string
	// BudgetResource is the campaign budget a budget recommendation is about.
	BudgetResource string
	// CurrentBudgetMicros and RecommendedBudgetMicros are a budget recommendation's amounts.
	CurrentBudgetMicros, RecommendedBudgetMicros int64
	// AdID is the responsive search ad an RSA recommendation changes.
	AdID   string
	Impact *RecImpact
}

// Recommendations reads the account's open recommendations (at most 100).
func (a Ads) Recommendations(ctx context.Context, customerID string) ([]Recommendation, error) {
	rows, err := a.search(ctx, customerID, "SELECT recommendation.resource_name, recommendation.type, recommendation.campaign FROM recommendation "+
		"WHERE recommendation.dismissed = FALSE LIMIT 100")
	if err != nil {
		return nil, err
	}
	var out []Recommendation
	for _, r := range rows {
		m := obj(r, "recommendation")
		rec := Recommendation{ResourceName: text(m, "resourceName"), Type: text(m, "type")}
		if c := text(m, "campaign"); c != "" {
			rec.CampaignID = c[strings.LastIndex(c, "/")+1:]
		}
		if rec.ResourceName != "" {
			out = append(out, rec)
		}
	}
	return out, nil
}

// ApplyRecommendation applies one recommendation as Google proposed it.
func (a Ads) ApplyRecommendation(ctx context.Context, customerID, resourceName string) error {
	return a.recommendationCall(ctx, customerID, "apply", resourceName)
}

// DismissRecommendation dismisses one recommendation.
func (a Ads) DismissRecommendation(ctx context.Context, customerID, resourceName string) error {
	return a.recommendationCall(ctx, customerID, "dismiss", resourceName)
}

func (a Ads) recommendationCall(ctx context.Context, customerID, verb, rn string) error {
	cid := CustomerDigits(customerID)
	if !strings.HasPrefix(rn, "customers/"+cid+"/recommendations/") {
		return fmt.Errorf("google ads: %q is not a recommendation of this account", rn)
	}
	return a.do(ctx, http.MethodPost, "/customers/"+cid+"/recommendations:"+verb, map[string]any{"operations": []map[string]any{{"resourceName": rn}}}, nil)
}

// CampaignAssetLinks lists a campaign's live campaign asset links.
func (a Ads) CampaignAssetLinks(ctx context.Context, customerID, campaignID string) ([]string, error) {
	if !digitsOnly.MatchString(campaignID) {
		return nil, fmt.Errorf("google ads: %q is not a campaign id", campaignID)
	}
	rows, err := a.search(ctx, customerID, "SELECT campaign.id, campaign_asset.resource_name, campaign_asset.status FROM campaign_asset WHERE campaign.id = "+campaignID+
		" AND campaign_asset.status != 'REMOVED' LIMIT 500")
	if err != nil {
		return nil, err
	}
	var out []string
	for _, r := range rows {
		if rn := text(obj(r, "campaignAsset"), "resourceName"); rn != "" {
			out = append(out, rn)
		}
	}
	return out, nil
}

// GroupFinalURLs reads the final URLs of the running Performance Max asset groups, by group id.
func (a Ads) GroupFinalURLs(ctx context.Context, customerID string) (map[string][]string, error) {
	rows, err := a.search(ctx, customerID, "SELECT campaign.status, asset_group.id, asset_group.status, asset_group.final_urls FROM asset_group "+
		"WHERE asset_group.status = 'ENABLED' AND campaign.status = 'ENABLED' LIMIT 50")
	if err != nil {
		return nil, err
	}
	out := map[string][]string{}
	for _, r := range rows {
		g := obj(r, "assetGroup")
		var urls []string
		if list, ok := g["finalUrls"].([]any); ok {
			for _, u := range list {
				if s, ok := u.(string); ok && s != "" {
					urls = append(urls, s)
				}
			}
		}
		out[idText(g["id"])] = urls
	}
	return out, nil
}

// SetGroupFinalURLs points an asset group's ads at new final URLs.
func (a Ads) SetGroupFinalURLs(ctx context.Context, customerID, groupID string, urls []string) error {
	if !digitsOnly.MatchString(groupID) || len(urls) == 0 {
		return fmt.Errorf("google ads: no final URL for asset group %q", groupID)
	}
	_, err := a.mutate(ctx, customerID, "assetGroups", []map[string]any{{"updateMask": "final_urls",
		"update": map[string]any{"resourceName": "customers/" + CustomerDigits(customerID) + "/assetGroups/" + groupID, "finalUrls": urls}}})
	return err
}

// LeadForm is a lead form asset: the business's name, a headline, a description, its privacy
// policy and the call to action (LEARN_MORE, GET_QUOTE, BOOK_NOW, SIGN_UP...). Leads are sent to
// WebhookURL with Secret (google_key) when given.
type LeadForm struct {
	// Name is the form's name in Google Ads, for the owner only.
	Name                                                                 string
	BusinessName, Headline, Description, PrivacyURL, CTA, CTADescription string
	WebhookURL, Secret                                                   string
}

// CampaignLeadForm is a lead form a campaign holds: its asset, its name in Google Ads ("" for one
// without) and the address its leads are sent to ("" for a form that keeps them in Google Ads).
type CampaignLeadForm struct{ Asset, Name, Webhook string }

// HasCampaignLeadForm reports whether a campaign already carries a lead form asset.
func (a Ads) HasCampaignLeadForm(ctx context.Context, customerID, campaignID string) (bool, error) {
	if !digitsOnly.MatchString(campaignID) {
		return false, fmt.Errorf("google ads: %q is not a campaign id", campaignID)
	}
	rows, err := a.search(ctx, customerID, "SELECT campaign.id, campaign_asset.resource_name, campaign_asset.field_type, campaign_asset.status FROM campaign_asset "+
		"WHERE campaign.id = "+campaignID+" AND campaign_asset.field_type = 'LEAD_FORM' AND campaign_asset.status != 'REMOVED' LIMIT 1")
	return len(rows) > 0, err
}

// CampaignLeadForms lists the campaign's lead forms.
func (a Ads) CampaignLeadForms(ctx context.Context, customerID, campaignID string) ([]CampaignLeadForm, error) {
	if !digitsOnly.MatchString(campaignID) {
		return nil, fmt.Errorf("google ads: %q is not a campaign id", campaignID)
	}
	rows, err := a.search(ctx, customerID, "SELECT campaign.id, campaign_asset.resource_name, campaign_asset.field_type, campaign_asset.status, asset.id, asset.resource_name, asset.name, asset.lead_form_asset.delivery_methods FROM campaign_asset "+
		"WHERE campaign.id = "+campaignID+" AND campaign_asset.field_type = 'LEAD_FORM' AND campaign_asset.status != 'REMOVED' LIMIT 20")
	if err != nil {
		return nil, err
	}
	out := make([]CampaignLeadForm, 0, len(rows))
	for _, r := range rows {
		asset := obj(r, "asset")
		f := CampaignLeadForm{Asset: text(asset, "resourceName"), Name: text(asset, "name")}
		methods, _ := obj(asset, "leadFormAsset")["deliveryMethods"].([]any)
		for _, m := range methods {
			method, _ := m.(map[string]any)
			if u := text(obj(method, "webhook"), "advertiserWebhookUrl"); u != "" {
				f.Webhook = u
			}
		}
		out = append(out, f)
	}
	return out, nil
}

// NameAsset gives an asset its name in Google Ads. Nobody who sees the ad reads it.
func (a Ads) NameAsset(ctx context.Context, customerID, asset, name string) error {
	if !strings.HasPrefix(asset, "customers/"+CustomerDigits(customerID)+"/assets/") || name == "" {
		return fmt.Errorf("google ads: %q is no asset of this account", asset)
	}
	_, err := a.mutate(ctx, customerID, "assets", []map[string]any{{"updateMask": "name",
		"update": map[string]any{"resourceName": asset, "name": name}}})
	return err
}

// LeadFormTermsAccepted reports whether the account accepted Google's lead form terms. They can be
// accepted in Google Ads only (the field is read-only). An answer without the setting is an error,
// so the caller does not take "unknown" for "no".
func (a Ads) LeadFormTermsAccepted(ctx context.Context, customerID string) (bool, error) {
	rows, err := a.search(ctx, customerID, "SELECT customer.id, customer.customer_agreement_setting.accepted_lead_form_terms FROM customer LIMIT 1")
	if err != nil {
		return false, err
	}
	if len(rows) > 0 {
		c, _ := rows[0]["customer"].(map[string]any)
		if s, ok := c["customerAgreementSetting"].(map[string]any); ok {
			yes, _ := s["acceptedLeadFormTerms"].(bool)
			return yes, nil
		}
	}
	return false, fmt.Errorf("google ads did not say whether the lead form terms are accepted")
}

// AddLeadForm creates a lead form asset (name, email and phone) and links it to the campaign; it
// returns the campaign asset link, for Undo.
func (a Ads) AddLeadForm(ctx context.Context, customerID, campaignID string, f LeadForm) (string, error) {
	if !digitsOnly.MatchString(campaignID) || f.PrivacyURL == "" || f.BusinessName == "" {
		return "", fmt.Errorf("google ads: a lead form needs the campaign, the business name and a privacy policy link")
	}
	cid := CustomerDigits(customerID)
	form := map[string]any{
		"businessName": f.BusinessName, "callToActionType": f.CTA, "callToActionDescription": f.CTADescription,
		"headline": f.Headline, "description": f.Description, "privacyPolicyUrl": f.PrivacyURL,
		"fields":             []map[string]any{{"inputType": "FULL_NAME"}, {"inputType": "EMAIL"}, {"inputType": "PHONE_NUMBER"}},
		"postSubmitHeadline": "Thank you", "postSubmitDescription": "We will be in touch soon.",
	}
	if f.WebhookURL != "" {
		form["deliveryMethods"] = []map[string]any{{"webhook": map[string]any{"advertiserWebhookUrl": f.WebhookURL,
			"googleSecret": f.Secret, "payloadSchemaVersion": "3"}}}
	}
	rn := "customers/" + cid + "/assets/-1"
	asset := map[string]any{"resourceName": rn, "leadFormAsset": form}
	if f.Name != "" {
		asset["name"] = f.Name
	}
	var out struct {
		Responses []struct {
			Link *struct {
				ResourceName string `json:"resourceName"`
			} `json:"campaignAssetResult"`
		} `json:"mutateOperationResponses"`
	}
	ops := []map[string]any{
		{"assetOperation": map[string]any{"create": asset}},
		{"campaignAssetOperation": map[string]any{"create": map[string]any{"campaign": "customers/" + cid + "/campaigns/" + campaignID,
			"asset": rn, "fieldType": "LEAD_FORM"}}},
	}
	if err := a.do(ctx, http.MethodPost, "/customers/"+cid+"/googleAds:mutate", map[string]any{"mutateOperations": ops}, &out); err != nil {
		return "", err
	}
	for _, r := range out.Responses {
		if r.Link != nil && r.Link.ResourceName != "" {
			return r.Link.ResourceName, nil
		}
	}
	return "", fmt.Errorf("google ads linked no lead form")
}

// Negative is an account-wide exclusion: a mobile app category (all apps is 69500) or a placement.
type Negative struct {
	AppCategory string `json:"app_category,omitempty"`
	Placement   string `json:"placement,omitempty"`
}

// AccountNegatives reads the account-wide exclusions MarketFlow manages (app categories and placements).
func (a Ads) AccountNegatives(ctx context.Context, customerID string) ([]Negative, error) {
	rows, err := a.search(ctx, customerID, "SELECT customer_negative_criterion.type, customer_negative_criterion.mobile_app_category.mobile_app_category_constant, "+
		"customer_negative_criterion.placement.url FROM customer_negative_criterion LIMIT 1000")
	if err != nil {
		return nil, err
	}
	var out []Negative
	for _, r := range rows {
		c := obj(r, "customerNegativeCriterion")
		n := Negative{Placement: text(obj(c, "placement"), "url")}
		if s := text(obj(c, "mobileAppCategory"), "mobileAppCategoryConstant"); s != "" {
			n.AppCategory = s[strings.LastIndex(s, "/")+1:]
		}
		out = append(out, n)
	}
	return out, nil
}

// AddAccountNegatives excludes app categories and placements from every campaign of the account
// (Performance Max respects account-level exclusions) and returns the criteria made, for Undo, and
// the entries Google refused (read from the partial failure's operation indexes), so the caller
// can stop asking for them. A batch Google refused entirely is not an error.
func (a Ads) AddAccountNegatives(ctx context.Context, customerID string, list []Negative) ([]string, []Negative, error) {
	var ops []map[string]any
	var sent []Negative
	for _, n := range list {
		switch {
		case n.AppCategory != "" && digitsOnly.MatchString(n.AppCategory):
			ops = append(ops, map[string]any{"create": map[string]any{"mobileAppCategory": map[string]any{
				"mobileAppCategoryConstant": "mobileAppCategoryConstants/" + n.AppCategory}}})
		case n.Placement != "":
			ops = append(ops, map[string]any{"create": map[string]any{"placement": map[string]any{"url": n.Placement}}})
		default:
			continue
		}
		sent = append(sent, n)
	}
	if len(ops) == 0 {
		return nil, nil, nil
	}
	// Partial failure: Google refuses some categories as exclusions (INVALID_MOBILE_APP_CATEGORY,
	// seen 2026-11-30); the others still go in. With partialFailure the results line up with the
	// operations and a refused one comes back empty, which is how the refused entries are known.
	var out struct {
		Results []struct {
			ResourceName string `json:"resourceName"`
		} `json:"results"`
		PartialFailureError *struct {
			Message string `json:"message"`
		} `json:"partialFailureError"`
	}
	// In batches of 25: one call with every app category ran past the client's time limit.
	var names []string
	var refused []Negative
	for start := 0; start < len(ops); start += 25 {
		end := min(start+25, len(ops))
		out.Results, out.PartialFailureError = nil, nil
		if err := a.do(ctx, http.MethodPost, "/customers/"+CustomerDigits(customerID)+"/customerNegativeCriteria:mutate",
			map[string]any{"operations": ops[start:end], "partialFailure": true}, &out); err != nil {
			if len(names) > 0 || len(refused) > 0 {
				return names, refused, nil // keep what was made (Undo removes it) and what was refused
			}
			return nil, nil, err
		}
		for i := start; i < end; i++ {
			k := i - start
			if k < len(out.Results) && out.Results[k].ResourceName != "" {
				names = append(names, out.Results[k].ResourceName)
			} else if out.PartialFailureError != nil {
				refused = append(refused, sent[i])
			}
		}
	}
	if len(names) == 0 && len(refused) == 0 {
		return nil, nil, fmt.Errorf("google ads made no exclusion")
	}
	return names, refused, nil
}

// GroupState is one asset group of a campaign as Google holds it, for the read-back.
type GroupState struct {
	ID        string   `json:"id"`
	Name      string   `json:"name"`
	Status    string   `json:"status"`
	FinalURLs []string `json:"final_urls"`
}

// CampaignGroups reads every non-removed asset group of one campaign, whatever its status.
func (a Ads) CampaignGroups(ctx context.Context, customerID, campaignID string) ([]GroupState, error) {
	if !digitsOnly.MatchString(campaignID) {
		return nil, fmt.Errorf("google ads: %q is not a campaign id", campaignID)
	}
	rows, err := a.search(ctx, customerID, "SELECT asset_group.id, asset_group.name, asset_group.status, asset_group.final_urls, campaign.id, campaign.status, "+
		"campaign.advertising_channel_type, campaign.advertising_channel_sub_type "+
		"FROM asset_group WHERE campaign.id = "+campaignID+" AND asset_group.status != 'REMOVED' LIMIT 50")
	if err != nil {
		return nil, err
	}
	var out []GroupState
	for _, r := range rows {
		g := obj(r, "assetGroup")
		c := obj(r, "campaign")
		s := GroupState{ID: idText(g["id"]), Name: text(g, "name"), Status: text(g, "status") + "/campaign " + text(c, "status") +
			" " + text(c, "advertisingChannelType") + "/" + text(c, "advertisingChannelSubType")}
		if list, ok := g["finalUrls"].([]any); ok {
			for _, u := range list {
				if v, ok := u.(string); ok {
					s.FinalURLs = append(s.FinalURLs, v)
				}
			}
		}
		out = append(out, s)
	}
	return out, nil
}

// RemoveAccountNegatives takes account-wide exclusions out again.
func (a Ads) RemoveAccountNegatives(ctx context.Context, customerID string, criteria []string) error {
	return a.removeAll(ctx, customerID, "customerNegativeCriteria", criteria)
}

// AppCategoryIDs lists the mobile app category ids Google has (mobile_app_category_constant), so
// every app can be excluded one category at a time (at most 500).
func (a Ads) AppCategoryIDs(ctx context.Context, customerID string) ([]string, error) {
	rows, err := a.search(ctx, customerID, "SELECT mobile_app_category_constant.id FROM mobile_app_category_constant LIMIT 500")
	if err != nil {
		return nil, err
	}
	var out []string
	for _, r := range rows {
		if id := idText(obj(r, "mobileAppCategoryConstant")["id"]); id != "" {
			out = append(out, id)
		}
	}
	return out, nil
}
