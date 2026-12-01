package google

import (
	"context"
	"fmt"
	"time"
)

// ClickCampaign is the campaign a Google ad click (gclid) belongs to.
type ClickCampaign struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// CampaignForGclid reads the campaign of one click from click_view. Google answers click_view only
// for a single day (segments.date) within the last 90 days, and shows a click there some time after
// it happened, so found is false both for a click of another day and for one not visible yet.
func (a Ads) CampaignForGclid(ctx context.Context, customerID, gclid string, day time.Time) (c ClickCampaign, found bool, err error) {
	if gclid == "" {
		return ClickCampaign{}, false, nil
	}
	q := "SELECT campaign.id, campaign.name, click_view.gclid FROM click_view WHERE click_view.gclid = '" +
		gaqlQuote(gclid) + "' AND segments.date = '" + day.Format(time.DateOnly) + "' LIMIT 1"
	rows, err := a.search(ctx, customerID, q)
	if err != nil {
		return ClickCampaign{}, false, fmt.Errorf("click view: %w", err)
	}
	if len(rows) == 0 {
		return ClickCampaign{}, false, nil
	}
	return clickCampaign(rows[0])
}

func clickCampaign(row map[string]any) (ClickCampaign, bool, error) {
	m, _ := row["campaign"].(map[string]any)
	id := fmt.Sprint(m["id"])
	if m == nil || m["id"] == nil || id == "" {
		return ClickCampaign{}, false, nil
	}
	name, _ := m["name"].(string)
	return ClickCampaign{ID: id, Name: name}, true, nil
}
