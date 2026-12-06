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
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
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
	// Exempt reports a tenant that keeps every feature whatever its plan: the platform owner and
	// demo tenants, the same tenants claims.IsGatingExempt lets through on requests. It is tenant
	// based because the worker's daily run has no signed-in caller. The platform owner has no
	// MarketFlow subscription row, so without it every ad feature showed as locked (2026-12-01).
	Exempt func(ctx context.Context, tenantID uuid.UUID) bool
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
	if g.Exempt != nil && g.Exempt(ctx, tenantID) {
		return true
	}
	e := g.Ents(ctx, tenantID.String())
	if e == nil {
		return false
	}
	return e.Bypass() || slices.Contains(e.Features, feature)
}

// Locked lists the ad features the plan lacks, for the campaign page; nil when it has them all or
// the plan cannot be read (a paying tenant is never told to buy what it may already have).
func (g *Gate) Locked(ctx context.Context, tenantID uuid.UUID) []Lock {
	if g == nil || g.Ents == nil || g.Ents(ctx, tenantID.String()) == nil {
		return nil
	}
	var out []Lock
	for _, l := range catalog {
		if !g.Has(ctx, tenantID, l.Feature) {
			out = append(out, l)
		}
	}
	return out
}

// ExemptTenants builds Gate.Exempt from the MarketFlow tenants table: the platform owner's tenant
// (its slug from config) and any tenant marked is_demo in its metadata. Answers are cached per
// tenant for ten minutes, so a page or a daily run does not read the row once per feature.
func ExemptTenants(db *ent.Client, platformSlug string) func(ctx context.Context, tenantID uuid.UUID) bool {
	type entry struct {
		exempt bool
		at     time.Time
	}
	var mu sync.Mutex
	cache := map[uuid.UUID]entry{}
	return func(ctx context.Context, tenantID uuid.UUID) bool {
		mu.Lock()
		if e, ok := cache[tenantID]; ok && time.Since(e.at) < 10*time.Minute {
			mu.Unlock()
			return e.exempt
		}
		mu.Unlock()
		t, err := db.Tenant.Get(ctx, tenantID)
		if err != nil {
			return false // unsure: the plan decides, as for any tenant
		}
		demo, _ := t.Metadata["is_demo"].(bool)
		exempt := demo || (platformSlug != "" && t.Slug == platformSlug)
		mu.Lock()
		cache[tenantID] = entry{exempt: exempt, at: time.Now()}
		mu.Unlock()
		return exempt
	}
}
