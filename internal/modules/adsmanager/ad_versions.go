package adsmanager

import (
	"context"
	"encoding/json"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/creativeasset"
)

// AdVersions maps each Meta ad of a launched boost to the Studio version its video came from: the
// main ad from the plan's asset, each extra from the asset kept on its state. A boost launched
// before extras kept their asset maps its extras by position when every planned extra was made.
// Ads whose asset is gone are left out. It reads the campaign's stored launch only.
func AdVersions(ctx context.Context, db *ent.Client, c *ent.Campaign) map[string]uuid.UUID {
	out := map[string]uuid.UUID{}
	raw, ok := c.Metadata["launch"]
	if !ok {
		return out
	}
	b, err := json.Marshal(raw)
	if err != nil {
		return out
	}
	var l stored
	if json.Unmarshal(b, &l) != nil {
		return out
	}
	assetOf := map[string]string{}
	if l.State.AdID != "" && l.Plan.AssetID != "" {
		assetOf[l.State.AdID] = l.Plan.AssetID
	}
	byPosition := len(l.Plan.ExtraAssetIDs) == len(l.State.Extras)
	for i, x := range l.State.Extras {
		if x.AdID == "" {
			continue
		}
		switch {
		case x.AssetID != "":
			assetOf[x.AdID] = x.AssetID
		case byPosition:
			assetOf[x.AdID] = l.Plan.ExtraAssetIDs[i]
		}
	}
	ids := make([]uuid.UUID, 0, len(assetOf))
	for _, a := range assetOf {
		if id, err := uuid.Parse(a); err == nil {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return out
	}
	assets, err := db.CreativeAsset.Query().Where(creativeasset.IDIn(ids...), creativeasset.TenantID(c.TenantID)).All(ctx)
	if err != nil {
		return out
	}
	version := map[string]uuid.UUID{}
	for _, a := range assets {
		version[a.ID.String()] = a.VersionID
	}
	for ad, asset := range assetOf {
		if v, ok := version[asset]; ok {
			out[ad] = v
		}
	}
	return out
}
