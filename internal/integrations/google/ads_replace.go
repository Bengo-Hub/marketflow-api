package google

import (
	"context"
	"fmt"
	"net/http"
	"strings"
)

// Replacing an asset group (owner, 2026-11-30): an asset group that sends its clicks to the linked
// Business Profile has no Final URL Google lets anyone set (VALUE_MUST_BE_UNSET), so the way to a
// lead page is a new asset group in the same campaign with that Final URL and the same assets,
// made in one all-or-nothing googleAds:mutate, then the old group paused once the new one is
// Eligible. MarketFlow does this only after the owner approves it.

// GroupCopy is what a new asset group copies from an old one.
type GroupCopy struct {
	// Links are the old group's asset links: the asset resource name and its field type.
	Links []GroupLink
	// SearchThemes and Audiences are the old group's signals (audience resource names).
	SearchThemes []string
	Audiences    []string
}

// GroupLink is one asset of a group.
type GroupLink struct{ Asset, FieldType string }

// ReadGroupCopy reads an asset group's assets and signals. Signals Google does not let MarketFlow
// read are left out (the group works without them); the assets are required.
func (a Ads) ReadGroupCopy(ctx context.Context, customerID, groupID string) (GroupCopy, error) {
	if !digitsOnly.MatchString(groupID) {
		return GroupCopy{}, fmt.Errorf("google ads: %q is not an asset group id", groupID)
	}
	rows, err := a.search(ctx, customerID, "SELECT asset_group.id, asset_group_asset.asset, asset_group_asset.field_type, asset_group_asset.status "+
		"FROM asset_group_asset WHERE asset_group.id = "+groupID+" AND asset_group_asset.status != 'REMOVED' LIMIT 500")
	if err != nil {
		return GroupCopy{}, err
	}
	var out GroupCopy
	for _, r := range rows {
		l := obj(r, "assetGroupAsset")
		if as, ft := text(l, "asset"), text(l, "fieldType"); as != "" && ft != "" {
			out.Links = append(out.Links, GroupLink{Asset: as, FieldType: ft})
		}
	}
	if len(out.Links) == 0 {
		return out, fmt.Errorf("google ads: asset group %s has no assets to copy", groupID)
	}
	sig, err := a.search(ctx, customerID, "SELECT asset_group.id, asset_group_signal.search_theme.text, asset_group_signal.audience.audience "+
		"FROM asset_group_signal WHERE asset_group.id = "+groupID+" LIMIT 100")
	if err == nil {
		for _, r := range sig {
			s := obj(r, "assetGroupSignal")
			if t := text(obj(s, "searchTheme"), "text"); t != "" {
				out.SearchThemes = append(out.SearchThemes, t)
			}
			if au := text(obj(s, "audience"), "audience"); au != "" {
				out.Audiences = append(out.Audiences, au)
			}
		}
	}
	return out, nil
}

// CreateGroupCopy makes a new enabled asset group in the campaign with the final URL and the
// copied assets and signals, in one googleAds:mutate (Google makes all of it or none), and returns
// the new group's resource name. No Business Profile is linked: the group opens finalURL.
func (a Ads) CreateGroupCopy(ctx context.Context, customerID, campaignID, name, finalURL string, c GroupCopy) (string, error) {
	if !digitsOnly.MatchString(campaignID) || !strings.HasPrefix(finalURL, "https://") || len(c.Links) == 0 {
		return "", fmt.Errorf("google ads: a new asset group needs a campaign, an https final URL and assets")
	}
	cid := CustomerDigits(customerID)
	group := "customers/" + cid + "/assetGroups/-1"
	ops := []map[string]any{{"assetGroupOperation": map[string]any{"create": map[string]any{
		"resourceName": group, "campaign": "customers/" + cid + "/campaigns/" + campaignID,
		"name": name, "finalUrls": []string{finalURL}, "status": "ENABLED"}}}}
	for _, l := range c.Links {
		if !strings.HasPrefix(l.Asset, "customers/"+cid+"/assets/") {
			return "", fmt.Errorf("google ads: %q is not in this account", l.Asset)
		}
		ops = append(ops, map[string]any{"assetGroupAssetOperation": map[string]any{"create": map[string]any{
			"assetGroup": group, "asset": l.Asset, "fieldType": l.FieldType}}})
	}
	for _, t := range c.SearchThemes {
		ops = append(ops, map[string]any{"assetGroupSignalOperation": map[string]any{"create": map[string]any{
			"assetGroup": group, "searchTheme": map[string]any{"text": t}}}})
	}
	for _, au := range c.Audiences {
		ops = append(ops, map[string]any{"assetGroupSignalOperation": map[string]any{"create": map[string]any{
			"assetGroup": group, "audience": map[string]any{"audience": au}}}})
	}
	var out struct {
		Responses []map[string]map[string]any `json:"mutateOperationResponses"`
	}
	if err := a.do(ctx, http.MethodPost, "/customers/"+cid+"/googleAds:mutate", map[string]any{"mutateOperations": ops}, &out); err != nil {
		return "", err
	}
	for _, r := range out.Responses {
		if g, ok := r["assetGroupResult"]; ok {
			if s, _ := g["resourceName"].(string); s != "" {
				return s, nil
			}
		}
	}
	return "", fmt.Errorf("google ads: the new asset group was not in the mutate response")
}

// AssetGroupPrimaryStatus reads an asset group's primary status (ELIGIBLE, LIMITED, NOT_ELIGIBLE,
// PENDING, PAUSED, REMOVED...).
func (a Ads) AssetGroupPrimaryStatus(ctx context.Context, customerID, groupID string) (string, error) {
	if !digitsOnly.MatchString(groupID) {
		return "", fmt.Errorf("google ads: %q is not an asset group id", groupID)
	}
	rows, err := a.search(ctx, customerID, "SELECT asset_group.id, asset_group.primary_status FROM asset_group WHERE asset_group.id = "+groupID)
	if err != nil {
		return "", err
	}
	if len(rows) == 0 {
		return "", fmt.Errorf("google ads: asset group %s not found", groupID)
	}
	return text(obj(rows[0], "assetGroup"), "primaryStatus"), nil
}

// SetAssetGroupStatus pauses (PAUSED) or enables (ENABLED) an asset group.
func (a Ads) SetAssetGroupStatus(ctx context.Context, customerID, groupID, status string) error {
	if !digitsOnly.MatchString(groupID) || (status != "PAUSED" && status != "ENABLED") {
		return fmt.Errorf("google ads: bad asset group status change %q %q", groupID, status)
	}
	_, err := a.mutate(ctx, customerID, "assetGroups", []map[string]any{{"updateMask": "status",
		"update": map[string]any{"resourceName": "customers/" + CustomerDigits(customerID) + "/assetGroups/" + groupID, "status": status}}})
	return err
}

// RemoveAssetGroup removes an asset group MarketFlow made (the Undo of a replacement).
func (a Ads) RemoveAssetGroup(ctx context.Context, customerID, resourceName string) error {
	return a.removeAll(ctx, customerID, "assetGroups", []string{resourceName})
}

// GroupIDOf is the id at the end of an asset group resource name.
func GroupIDOf(resourceName string) string {
	i := strings.LastIndex(resourceName, "/")
	if i < 0 {
		return ""
	}
	return resourceName[i+1:]
}
