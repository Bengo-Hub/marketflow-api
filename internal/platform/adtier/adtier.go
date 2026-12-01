// Package adtier says which ad optimisations a tenant's plan includes (owner, 2026-12-01, plan
// section M3, "Laddered"): Starter posts organically only; Lite gets each platform's own creative
// automation, search themes and the free auto-optimiser fixes; Growth adds Google-made images in
// Brand images, the one-click Approve for video uploads and up to 15 videos per asset group; Pro
// adds sharing Google-made images with Meta and TikTok, CRM audience signals and Check now;
// Business has everything. The codes are subscriptions-api plan features (cmd/seed
// plans_marketflow.go marketflowAdsFeatures). A tenant on the demo or platform owner bypass keeps
// everything. An unread plan (subscriptions-api not answering) grants nothing this time: the
// optimiser skips the step and tries again on its next run.
package adtier

import (
	"context"
	"slices"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/platform/subscriptions"
)

// Feature codes.
const (
	AutoOptimise = "ads_auto_optimise"
	GoogleImages = "ads_google_images"
	AssetUploads = "ads_asset_uploads"
	CrossShare   = "ads_cross_share"
	CRMSignals   = "ads_crm_signals"
	CheckNow     = "ads_check_now"
)

// Lock names a feature the plan lacks and the plan that adds it.
type Lock struct {
	Feature string `json:"feature"`
	Plan    string `json:"plan"`
	Label   string `json:"label"`
}

// catalog is each feature's lowest plan and what it does, in the owner's words.
var catalog = []Lock{
	{AutoOptimise, "Lite", "Automatic improvements on Google, Meta and TikTok, with search themes"},
	{GoogleImages, "Growth", "Pictures Google makes for your campaigns copied into Brand images"},
	{AssetUploads, "Growth", "Up to 15 videos per asset group, uploaded to your YouTube channel with one Approve"},
	{CrossShare, "Pro", "Google-made pictures used in your Meta and TikTok ads and posts"},
	{CRMSignals, "Pro", "Audience signals from your CRM"},
	{CheckNow, "Pro", "Check now"},
}

// LockOf is the lock entry of a feature (its plan and label).
func LockOf(feature string) Lock {
	for _, l := range catalog {
		if l.Feature == feature {
			return l
		}
	}
	return Lock{Feature: feature, Plan: "a higher", Label: feature}
}

// Gate reads the tenant's plan. Ents is subscriptions Client.Snapshot's cached read; a nil Gate
// (tests, a service without subscriptions configured) allows everything.
type Gate struct {
	Ents func(ctx context.Context, tenantID string) *subscriptions.Entitlements
}

// FromClient builds the gate on the subscriptions client's cached snapshot.
func FromClient(c *subscriptions.Client) *Gate {
	if c == nil {
		return nil
	}
	return &Gate{Ents: func(ctx context.Context, tid string) *subscriptions.Entitlements {
		e, _ := c.Snapshot(ctx, tid, false)
		return e
	}}
}

// Has reports whether the tenant's plan includes the feature (the demo bypass includes all).
func (g *Gate) Has(ctx context.Context, tenantID uuid.UUID, feature string) bool {
	if g == nil || g.Ents == nil {
		return true
	}
	e := g.Ents(ctx, tenantID.String())
	if e == nil {
		return false
	}
	return e.IsDemoBypass || slices.Contains(e.Features, feature)
}

// Locked lists the ad features the plan lacks, for the campaign page; nil when it has them all.
func (g *Gate) Locked(ctx context.Context, tenantID uuid.UUID) []Lock {
	var out []Lock
	for _, l := range catalog {
		if !g.Has(ctx, tenantID, l.Feature) {
			out = append(out, l)
		}
	}
	return out
}
