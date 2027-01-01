package google

import (
	"context"
	"fmt"
	"net/http"
	"strings"
)

// What Google made and what MarketFlow added, per asset group, plus search themes and audience
// signals (owner, 2026-12-01, plan M2; docs read 2026-12-01):
//   - asset_group_asset.source is ADVERTISER or AUTOMATICALLY_CREATED
//     (developers.google.com/google-ads/api/performance-max/troubleshooting, asset-reporting);
//   - AssetGroupSignal holds a search_theme (up to 50 per asset group, support.google.com/google-ads/
//     answer/14767319) or an audience; signals are created and removed, never updated, and a theme
//     reads back approval_status and disapproval_reasons (reference v26 AssetGroupSignal);
//   - a custom segment (CustomAudience, type AUTO, KEYWORD and URL members) is the audience signal
//     any account may use; Customer Match lists need 90 days and USD 50,000 of spend for targeting.

// Asset sources as MarketFlow reports them.
const (
	SourceOurs   = "ours"
	SourceGoogle = "google"
)

// AssetRow is one asset in an asset group.
type AssetRow struct {
	GroupID      string `json:"-"`
	CampaignID   string `json:"-"`
	CampaignName string `json:"-"`
	ID           string `json:"id"`
	FieldType    string `json:"field_type"`
	Source       string `json:"source"`
	Type         string `json:"type"`
	Text         string `json:"text,omitempty"`
	ImageURL     string `json:"image_url,omitempty"`
	Width        int64  `json:"width,omitempty"`
	Height       int64  `json:"height,omitempty"`
	YouTubeID    string `json:"youtube_id,omitempty"`
	// PrimaryStatus is Google's serving verdict on the asset in its group (ELIGIBLE, LIMITED,
	// NOT_ELIGIBLE, PAUSED, PENDING, REMOVED). It replaces performance_label, which the
	// asset_group_asset resource no longer has (v22 to v26 field reference, read 2026-12-01): asking
	// for it made the whole read fail with UNRECOGNIZED_FIELD.
	PrimaryStatus string `json:"primary_status,omitempty"`
	Status        string `json:"status"`
	// Approval is set when Google's review limits or refuses the asset (APPROVED_LIMITED,
	// AREA_OF_INTEREST_ONLY, DISAPPROVED), with the policies it names. PrimaryStatus alone hides
	// it: in a paused campaign every asset is NOT_ELIGIBLE (v26 field reference, read 2027-01-01).
	Approval     string   `json:"approval,omitempty"`
	PolicyTopics []string `json:"policy_topics,omitempty"`
}

// GroupDetail is one asset group with every asset in it.
type GroupDetail struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	AdStrength string `json:"ad_strength"`
	Status     string `json:"status"`
	// Approval is Google's review of the group as a whole (APPROVED_LIMITED or DISAPPROVED). A
	// campaign can be "limited by policy" while no single asset is (read live, 2027-01-01).
	Approval string     `json:"approval,omitempty"`
	Assets   []AssetRow `json:"assets"`
}

// heldBack turns Google's reasons of a group or an asset in it into an approval status: "approved
// but limited by policies" and "refused" (AssetGroupPrimaryStatusReason and
// AssetLinkPrimaryStatusReason, v26, read 2027-01-01).
func heldBack(m map[string]any) string {
	out := ""
	list, _ := m["primaryStatusReasons"].([]any)
	for _, r := range list {
		switch r {
		case "ASSET_GROUP_DISAPPROVED", "ASSET_DISAPPROVED":
			return "DISAPPROVED"
		case "ASSET_GROUP_LIMITED", "ASSET_APPROVED_LABELED":
			out = "APPROVED_LIMITED"
		}
	}
	return out
}

// assetRowsQuery reads asset group assets with their source; where narrows it.
const assetRowsQuery = "SELECT asset_group.id, campaign.id, campaign.name, asset_group_asset.field_type, asset_group_asset.source, " +
	"asset_group_asset.status, asset_group_asset.primary_status, asset_group_asset.primary_status_reasons, asset_group_asset.policy_summary.approval_status, " +
	"asset_group_asset.policy_summary.policy_topic_entries, asset.id, asset.type, asset.text_asset.text, " +
	"asset.image_asset.full_size.url, asset.image_asset.full_size.width_pixels, asset.image_asset.full_size.height_pixels, " +
	"asset.youtube_video_asset.youtube_video_id FROM asset_group_asset WHERE "

func assetRowOf(r map[string]any) AssetRow {
	l, as, c := obj(r, "assetGroupAsset"), obj(r, "asset"), obj(r, "campaign")
	full := obj(obj(as, "imageAsset"), "fullSize")
	row := AssetRow{GroupID: idText(obj(r, "assetGroup")["id"]), CampaignID: idText(c["id"]), CampaignName: text(c, "name"),
		ID: idText(as["id"]), FieldType: text(l, "fieldType"), Source: SourceOurs, Type: text(as, "type"),
		Text: text(obj(as, "textAsset"), "text"), ImageURL: text(full, "url"), Width: int64Of(full["widthPixels"]),
		Height: int64Of(full["heightPixels"]), YouTubeID: text(obj(as, "youtubeVideoAsset"), "youtubeVideoId"),
		PrimaryStatus: text(l, "primaryStatus"), Status: text(l, "status")}
	if text(l, "source") == "AUTOMATICALLY_CREATED" {
		row.Source = SourceGoogle
	}
	ps := obj(l, "policySummary")
	switch s := text(ps, "approvalStatus"); s {
	case "APPROVED_LIMITED", "AREA_OF_INTEREST_ONLY", "DISAPPROVED":
		row.Approval, row.PolicyTopics = s, policyTopics(ps)
	default:
		row.Approval = heldBack(l)
	}
	return row
}

// policyTopics names the policies that hold an item back. A DESCRIPTIVE or BROADENING entry limits
// nothing (PolicyTopicEntryType, read 2027-01-01), so it is no reason.
func policyTopics(summary map[string]any) []string {
	var out []string
	list, _ := summary["policyTopicEntries"].([]any)
	for _, e := range list {
		m, _ := e.(map[string]any)
		if t := text(m, "topic"); t != "" && text(m, "type") != "DESCRIPTIVE" && text(m, "type") != "BROADENING" {
			out = append(out, t)
		}
	}
	return out
}

// CampaignAssets reads every live asset group of a campaign with its assets, ours and Google's.
func (a Ads) CampaignAssets(ctx context.Context, customerID, campaignID string) ([]GroupDetail, error) {
	if !digitsOnly.MatchString(campaignID) {
		return nil, fmt.Errorf("google ads: %q is not a campaign id", campaignID)
	}
	rows, err := a.search(ctx, customerID, "SELECT campaign.id, asset_group.id, asset_group.name, asset_group.ad_strength, asset_group.status, asset_group.primary_status_reasons FROM asset_group "+
		"WHERE campaign.id = "+campaignID+" AND asset_group.status != 'REMOVED' LIMIT 50")
	if err != nil {
		return nil, err
	}
	var out []GroupDetail
	at := map[string]int{}
	for _, r := range rows {
		g := obj(r, "assetGroup")
		at[idText(g["id"])] = len(out)
		out = append(out, GroupDetail{ID: idText(g["id"]), Name: text(g, "name"), AdStrength: text(g, "adStrength"), Status: text(g, "status"), Approval: heldBack(g), Assets: []AssetRow{}})
	}
	if len(out) == 0 {
		return out, nil
	}
	rows, err = a.search(ctx, customerID, assetRowsQuery+"campaign.id = "+campaignID+" AND asset_group_asset.status != 'REMOVED' LIMIT 2000")
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		row := assetRowOf(r)
		if i, ok := at[row.GroupID]; ok {
			out[i].Assets = append(out[i].Assets, row)
		}
	}
	return out, nil
}

// GeneratedImages lists the pictures Google made in the running Performance Max campaigns.
func (a Ads) GeneratedImages(ctx context.Context, customerID string) ([]AssetRow, error) {
	rows, err := a.search(ctx, customerID, assetRowsQuery+"asset_group_asset.source = 'AUTOMATICALLY_CREATED' AND asset.type = 'IMAGE' "+
		"AND "+a.reach()+" AND asset_group.status = 'ENABLED' AND asset_group_asset.status != 'REMOVED' LIMIT 500")
	if err != nil {
		return nil, err
	}
	out := make([]AssetRow, 0, len(rows))
	for _, r := range rows {
		if row := assetRowOf(r); row.ImageURL != "" {
			out = append(out, row)
		}
	}
	return out, nil
}

// Signal is one asset group signal: a search theme or an audience.
type Signal struct {
	ResourceName       string   `json:"-"`
	GroupID            string   `json:"-"`
	Theme              string   `json:"text,omitempty"`
	Audience           string   `json:"-"`
	ApprovalStatus     string   `json:"approval_status,omitempty"`
	DisapprovalReasons []string `json:"disapproval_reasons,omitempty"`
}

// Signals reads the signals of one campaign's asset groups, or of every running group with "".
func (a Ads) Signals(ctx context.Context, customerID, campaignID string) ([]Signal, error) {
	where := "asset_group.status = 'ENABLED' AND " + a.reach()
	if campaignID != "" {
		if !digitsOnly.MatchString(campaignID) {
			return nil, fmt.Errorf("google ads: %q is not a campaign id", campaignID)
		}
		where = "campaign.id = " + campaignID + " AND asset_group.status != 'REMOVED'"
	}
	rows, err := a.search(ctx, customerID, "SELECT campaign.id, campaign.status, asset_group.id, asset_group.status, asset_group_signal.resource_name, asset_group_signal.search_theme.text, "+
		"asset_group_signal.approval_status, asset_group_signal.disapproval_reasons, asset_group_signal.audience.audience "+
		"FROM asset_group_signal WHERE "+where+" LIMIT 5000")
	if err != nil {
		return nil, err
	}
	out := make([]Signal, 0, len(rows))
	for _, r := range rows {
		s := obj(r, "assetGroupSignal")
		sig := Signal{ResourceName: text(s, "resourceName"), GroupID: idText(obj(r, "assetGroup")["id"]),
			Theme: text(obj(s, "searchTheme"), "text"), Audience: text(obj(s, "audience"), "audience"),
			ApprovalStatus: text(s, "approvalStatus")}
		if list, ok := s["disapprovalReasons"].([]any); ok {
			for _, x := range list {
				if v, ok := x.(string); ok && v != "" {
					sig.DisapprovalReasons = append(sig.DisapprovalReasons, v)
				}
			}
		}
		out = append(out, sig)
	}
	return out, nil
}

// MaxSearchThemes is Google's limit per asset group (Help 14767319, read 2026-12-01).
const MaxSearchThemes = 50

// AddSearchThemes adds themes to an asset group with partial failure, so a theme Google refuses
// (a policy word, too long) never holds back the others. It returns the signals made, for Undo,
// and the themes refused with Google's reason.
func (a Ads) AddSearchThemes(ctx context.Context, customerID, groupID string, themes []string) (made []string, refused map[string]string, err error) {
	if !digitsOnly.MatchString(groupID) || len(themes) == 0 {
		return nil, nil, fmt.Errorf("google ads: no search themes for asset group %q", groupID)
	}
	cid := CustomerDigits(customerID)
	ops := make([]map[string]any, 0, len(themes))
	for _, t := range themes {
		ops = append(ops, map[string]any{"create": map[string]any{"assetGroup": "customers/" + cid + "/assetGroups/" + groupID,
			"searchTheme": map[string]any{"text": t}}})
	}
	var out struct {
		Results []struct {
			ResourceName string `json:"resourceName"`
		} `json:"results"`
		PartialFailureError *struct {
			Message string `json:"message"`
			Details []struct {
				Errors []struct {
					Message  string `json:"message"`
					Location struct {
						Path []struct {
							FieldName string `json:"fieldName"`
							Index     *int   `json:"index"`
						} `json:"fieldPathElements"`
					} `json:"location"`
				} `json:"errors"`
			} `json:"details"`
		} `json:"partialFailureError"`
	}
	if err := a.do(ctx, http.MethodPost, "/customers/"+cid+"/assetGroupSignals:mutate",
		map[string]any{"operations": ops, "partialFailure": true}, &out); err != nil {
		return nil, nil, err
	}
	refused = map[string]string{}
	for i, r := range out.Results {
		if r.ResourceName != "" {
			made = append(made, r.ResourceName)
		} else if i < len(themes) {
			refused[themes[i]] = "refused"
		}
	}
	if pf := out.PartialFailureError; pf != nil {
		for _, d := range pf.Details {
			for _, e := range d.Errors {
				for _, p := range e.Location.Path {
					if p.FieldName == "operations" && p.Index != nil && *p.Index < len(themes) {
						refused[themes[*p.Index]] = e.Message
					}
				}
			}
		}
	}
	if len(made) == 0 && len(refused) > 0 {
		msg := "google ads added no search theme"
		if pf := out.PartialFailureError; pf != nil && pf.Message != "" {
			msg += ": " + pf.Message
		}
		return nil, refused, fmt.Errorf("%s", msg)
	}
	return made, refused, nil
}

// RemoveSignals takes asset group signals out (Undo of themes or an audience signal).
func (a Ads) RemoveSignals(ctx context.Context, customerID string, signals []string) error {
	return a.removeAll(ctx, customerID, "assetGroupSignals", signals)
}

// AudienceSignal is a custom segment made from what the business sells, what its leads asked about
// and the deals it won (keywords) and its own website (URL).
type AudienceSignal struct {
	Name     string
	Keywords []string
	URLs     []string
}

// AddAudienceSignal makes a custom segment and an asset-group audience on it, and adds the audience
// to the group as a signal. It returns the signal (for Undo; the segment and audience stay in the
// account's library, unused once the signal is removed).
func (a Ads) AddAudienceSignal(ctx context.Context, customerID, groupID string, s AudienceSignal) (string, error) {
	if !digitsOnly.MatchString(groupID) || (len(s.Keywords) == 0 && len(s.URLs) == 0) {
		return "", fmt.Errorf("google ads: nothing to build an audience signal from")
	}
	cid := CustomerDigits(customerID)
	var members []map[string]any
	for _, k := range s.Keywords {
		members = append(members, map[string]any{"memberType": "KEYWORD", "keyword": k})
	}
	for _, u := range s.URLs {
		members = append(members, map[string]any{"memberType": "URL", "url": u})
	}
	names, err := a.mutate(ctx, customerID, "customAudiences", []map[string]any{{"create": map[string]any{
		"name": s.Name, "type": "AUTO", "description": "Made by MarketFlow", "members": members}}})
	if err != nil || len(names) == 0 || names[0] == "" {
		return "", fmt.Errorf("google ads custom segment: %w", errOr(err))
	}
	group := "customers/" + cid + "/assetGroups/" + groupID
	aud, err := a.mutate(ctx, customerID, "audiences", []map[string]any{{"create": map[string]any{
		"name": s.Name, "scope": "ASSET_GROUP", "assetGroup": group,
		"dimensions": []map[string]any{{"audienceSegments": map[string]any{"segments": []map[string]any{
			{"customAudience": map[string]any{"customAudience": names[0]}}}}}}}}})
	if err != nil || len(aud) == 0 || aud[0] == "" {
		return "", fmt.Errorf("google ads audience: %w", errOr(err))
	}
	sig, err := a.mutate(ctx, customerID, "assetGroupSignals", []map[string]any{{"create": map[string]any{
		"assetGroup": group, "audience": map[string]any{"audience": aud[0]}}}})
	if err != nil || len(sig) == 0 || sig[0] == "" {
		return "", fmt.Errorf("google ads audience signal: %w", errOr(err))
	}
	return sig[0], nil
}

func errOr(err error) error {
	if err != nil {
		return err
	}
	return fmt.Errorf("no resource in the answer")
}

// ThemeOK reports a search theme Google would take: 1 to 80 characters, at most 10 words, letters,
// digits, spaces and & ' - only (TOO_LONG, TOO_MANY_WORDS, ILLEGAL_CHARS otherwise).
func ThemeOK(t string) bool {
	t = strings.TrimSpace(t)
	if t == "" || len([]rune(t)) > 80 || len(strings.Fields(t)) > 10 {
		return false
	}
	for _, r := range t {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == ' ', r == '&', r == '\'', r == '-':
		case r > 127 && r != ' ':
		default:
			return false
		}
	}
	return true
}
