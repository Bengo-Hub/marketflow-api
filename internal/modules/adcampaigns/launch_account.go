package adcampaigns

import (
	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
)

// linkLaunchAccount gives a record that a boost launched on Meta its ad account and the platform
// row key, for when the platform list does not show the campaign yet (read before it existed, or
// cached). The row then offers what a platform row offers, Delete on Meta included, instead of
// only deleting MarketFlow's record. The account is the one the boost was launched with
// (metadata.launch.plan.ad_account_connected_id, written by adsmanager).
func linkLaunchAccount(r *Row, c *ent.Campaign) {
	if r.Platform != Meta || r.ExternalID == "" {
		return
	}
	l, _ := c.Metadata["launch"].(map[string]any)
	p, _ := l["plan"].(map[string]any)
	id, _ := p["ad_account_connected_id"].(string)
	if _, err := uuid.Parse(id); err != nil {
		return
	}
	r.AccountID = id
	r.Key = Meta + ":" + id + ":" + r.ExternalID
}
