package google

import (
	"context"
	"fmt"
	"regexp"
)

// CampaignHealth is what a stuck campaign's settings say beyond its primary status: the customer
// acquisition and retention target options (campaign_goal_config, API v26) and each asset
// group's ad strength and status. Fields Google did not answer stay empty.
type CampaignHealth struct {
	// RetentionTarget is campaign_retention_settings.target_option: TARGET_ALL (bid higher for
	// lapsed customers, still reach everyone) or TARGET_SPECIFIC (only lapsed customers).
	RetentionTarget string `json:"retention_target,omitempty"`
	// AcquisitionTarget is campaign_new_customer_acquisition_settings.target_option:
	// TARGET_SPECIFIC is new customers only.
	AcquisitionTarget string        `json:"acquisition_target,omitempty"`
	AssetGroups       []AssetGroupH `json:"asset_groups,omitempty"`
	// GoalsErr is why the goal settings could not be read (empty when they were), so a rejected
	// field shows instead of silently hiding the retention check.
	GoalsErr string `json:"-"`
}

// AssetGroupH is one asset group's ad strength (POOR, AVERAGE, GOOD, EXCELLENT, PENDING) and
// primary status reasons.
type AssetGroupH struct {
	Name       string   `json:"name"`
	AdStrength string   `json:"ad_strength,omitempty"`
	Status     string   `json:"status,omitempty"`
	Reasons    []string `json:"reasons,omitempty"`
}

var digitsOnly = regexp.MustCompile(`^\d+$`)

// CampaignHealth reads one campaign's goal settings and asset groups (read only). The error is
// set only when both reads fail.
func (a Ads) CampaignHealth(ctx context.Context, customerID, campaignID string) (CampaignHealth, error) {
	var h CampaignHealth
	if !digitsOnly.MatchString(campaignID) {
		return h, fmt.Errorf("google ads: %q is not a campaign id", campaignID)
	}
	rn := "customers/" + CustomerDigits(customerID) + "/campaigns/" + campaignID
	goals, gerr := a.search(ctx, customerID, "SELECT campaign_goal_config.goal_type, campaign_goal_config.campaign_retention_settings.target_option, "+
		"campaign_goal_config.campaign_new_customer_acquisition_settings.target_option FROM campaign_goal_config "+
		"WHERE campaign_goal_config.campaign = '"+rn+"'")
	for _, r := range goals {
		g, _ := r["campaignGoalConfig"].(map[string]any)
		if rs, ok := g["campaignRetentionSettings"].(map[string]any); ok {
			if s, _ := rs["targetOption"].(string); s != "" {
				h.RetentionTarget = s
			}
		}
		if as, ok := g["campaignNewCustomerAcquisitionSettings"].(map[string]any); ok {
			if s, _ := as["targetOption"].(string); s != "" {
				h.AcquisitionTarget = s
			}
		}
	}
	groups, aerr := a.search(ctx, customerID, "SELECT campaign.resource_name, asset_group.name, asset_group.ad_strength, asset_group.primary_status, "+
		"asset_group.primary_status_reasons FROM asset_group WHERE campaign.resource_name = '"+rn+"' AND asset_group.status != 'REMOVED' LIMIT 50")
	for _, r := range groups {
		g, _ := r["assetGroup"].(map[string]any)
		ag := AssetGroupH{}
		ag.Name, _ = g["name"].(string)
		ag.AdStrength, _ = g["adStrength"].(string)
		ag.Status, _ = g["primaryStatus"].(string)
		if rs, ok := g["primaryStatusReasons"].([]any); ok {
			for _, x := range rs {
				if s, ok := x.(string); ok {
					ag.Reasons = append(ag.Reasons, s)
				}
			}
		}
		h.AssetGroups = append(h.AssetGroups, ag)
	}
	if gerr != nil && aerr != nil {
		return h, gerr
	}
	if gerr != nil {
		h.GoalsErr = gerr.Error()
	}
	return h, nil
}
