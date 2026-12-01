package google

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
)

// A Customer Match list as an asset group's audience signal (plan section N). An asset group
// signal can only be created or removed; the Audience behind it is changed through
// AudienceService (developers.google.com/google-ads/api/performance-max/asset-group-signals, read
// 2026-12-01). An audience segment dimension takes user_list segments
// (AudienceSegment.user_list.user_list = customers/{id}/userLists/{id}) next to custom audiences.

// AudienceState is an audience as Google holds it: its scope and its dimensions as sent back.
type AudienceState struct {
	ResourceName string
	Scope        string // CUSTOMER or ASSET_GROUP
	Dimensions   []any
}

// UserListExists reports whether a user list id is a list of the account (a Data Manager list id
// is the Google Ads user list id; this read confirms it before the list is used).
func (a Ads) UserListExists(ctx context.Context, customerID, listID string) (bool, error) {
	if !digitsOnly.MatchString(listID) {
		return false, fmt.Errorf("google ads: %q is not a list id", listID)
	}
	rows, err := a.search(ctx, customerID, "SELECT user_list.id, user_list.name FROM user_list WHERE user_list.id = "+listID+" LIMIT 1")
	return len(rows) > 0, err
}

// Audience reads one audience's scope and dimensions.
func (a Ads) Audience(ctx context.Context, customerID, rn string) (AudienceState, error) {
	if !strings.HasPrefix(rn, "customers/"+CustomerDigits(customerID)+"/audiences/") || strings.ContainsAny(rn, "' ") {
		return AudienceState{}, fmt.Errorf("google ads: %q is not an audience of this account", rn)
	}
	rows, err := a.search(ctx, customerID, "SELECT audience.resource_name, audience.scope, audience.dimensions FROM audience "+
		"WHERE audience.resource_name = '"+rn+"' LIMIT 1")
	if err != nil {
		return AudienceState{}, err
	}
	if len(rows) == 0 {
		return AudienceState{}, fmt.Errorf("google ads: audience %s not found", rn)
	}
	m := obj(rows[0], "audience")
	dims, _ := m["dimensions"].([]any)
	return AudienceState{ResourceName: rn, Scope: text(m, "scope"), Dimensions: dims}, nil
}

// SetAudienceDimensions replaces an audience's dimensions (Undo writes the old ones back).
func (a Ads) SetAudienceDimensions(ctx context.Context, customerID, rn string, dims []any) error {
	if !strings.HasPrefix(rn, "customers/"+CustomerDigits(customerID)+"/audiences/") || len(dims) == 0 {
		return fmt.Errorf("google ads: nothing to set on audience %q", rn)
	}
	_, err := a.mutate(ctx, customerID, "audiences", []map[string]any{{"updateMask": "dimensions",
		"update": map[string]any{"resourceName": rn, "dimensions": dims}}})
	return err
}

// UserListResource is a user list's resource name.
func UserListResource(customerID, listID string) string {
	return "customers/" + CustomerDigits(customerID) + "/userLists/" + listID
}

// WithUserList returns dims with the list added as a segment of the first audience segment
// dimension (or a new one), and whether it was already there.
func WithUserList(dims []any, userList string) ([]any, bool) {
	b, _ := json.Marshal(dims)
	var out []any
	_ = json.Unmarshal(b, &out) // a deep copy, so the old dimensions stay intact for Undo
	seg := map[string]any{"userList": map[string]any{"userList": userList}}
	for _, d := range out {
		m, _ := d.(map[string]any)
		as, ok := m["audienceSegments"].(map[string]any)
		if !ok {
			continue
		}
		list, _ := as["segments"].([]any)
		for _, s := range list {
			if text(obj(s.(map[string]any), "userList"), "userList") == userList {
				return out, true
			}
		}
		as["segments"] = append(list, seg)
		return out, false
	}
	return append(out, map[string]any{"audienceSegments": map[string]any{"segments": []any{seg}}}), false
}

// AddUserListSignal makes an asset-group audience on the list and adds it to the group as a
// signal; it returns the signal, for Undo.
func (a Ads) AddUserListSignal(ctx context.Context, customerID, groupID, userList, name string) (string, error) {
	if !digitsOnly.MatchString(groupID) || !strings.HasPrefix(userList, "customers/"+CustomerDigits(customerID)+"/userLists/") {
		return "", fmt.Errorf("google ads: no list signal for asset group %q", groupID)
	}
	group := "customers/" + CustomerDigits(customerID) + "/assetGroups/" + groupID
	dims, _ := WithUserList(nil, userList)
	aud, err := a.mutate(ctx, customerID, "audiences", []map[string]any{{"create": map[string]any{
		"name": name, "scope": "ASSET_GROUP", "assetGroup": group, "dimensions": dims}}})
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
