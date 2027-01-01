// Package videoshare lets one business post another business's approved Studio video, with a
// request and consent on both sides (owner, 2026-12-01): "link the video rather than duplicate,
// allow more than one tenant to share a video via proper request and consent so that this does
// not create a loophole".
//
// A share grants the target business two things for one approved version only: seeing the video
// in its Studio (marked "Shared by <business>", read only) and posting it organically to its own
// connected accounts. It never grants editing, boosting or ads, any other asset, or the source's
// leads, accounts or data. The target's posts read the source's file through the share row
// (publishing resolves it); nothing is copied. The source's media lifecycle keeps the file while
// a share is live, and ending a share (revoked, its time up, or the ad deleted) stops new posts
// while leaving published posts alone.
package videoshare

import (
	"context"
	"encoding/json"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
	tenantmod "github.com/bengobox/marketflow-api/internal/modules/tenant"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
)

// PolicyKey is the service_config key of the sharing policy: a JSON object (see Policy). The
// pair rules (mode, pairs) and the plan feature come from the platform's row only, so a tenant
// row can never widen who may share with whom; a tenant row may switch sharing off for that
// business ("enabled": false) and set its own limits.
const PolicyKey = "creative.video_sharing"

// DefaultPolicy is the documented fallback while the platform row is unset: sharing on between
// businesses of a similar kind (owner, 2027-01-01: "only businesses with similar use cases should
// share videos") and the listed pairs (Codevertex to the public Codevertex Demo business, for app
// reviews), five pending at a time, ten requests or offers a day, a share lasts 30 days, a request
// waits 14 days and a share code 7 days, no plan feature required.
const DefaultPolicy = `{"enabled":true,"mode":"similar","pairs":["codevertex>codevertex-demo"],"similar":["retail,ecommerce","restaurant,hospitality"],"max_pending":5,"requests_per_day":10,"share_days":30,"pending_days":14,"code_days":7,"required_feature":""}`

// Modes.
const (
	// ModePairs allows only the listed source>target pairs ("*" on either side matches any slug).
	ModePairs = "pairs"
	// ModeSimilar allows the listed pairs and any two businesses of the same type, or of types that
	// stand in one Similar entry. "Other business" says nothing about a business, so it is like none.
	ModeSimilar = "similar"
	// ModeOpen allows any two businesses, still with the request, consent and limits.
	ModeOpen = "open"
)

// Policy is the sharing setting.
type Policy struct {
	Enabled bool   `json:"enabled"`
	Mode    string `json:"mode"`
	// Pairs are "source-slug>target-slug" entries for ModePairs and ModeSimilar.
	Pairs []string `json:"pairs"`
	// Similar are groups of business types that may share with each other ("retail,ecommerce").
	Similar []string `json:"similar"`
	// MaxPending caps a business's requests and offers waiting for an answer.
	MaxPending int `json:"max_pending"`
	// RequestsPerDay caps a business's requests, offers and share codes, refused ones included,
	// over the last 24 hours.
	RequestsPerDay int `json:"requests_per_day"`
	// ShareDays is how long an approved share lasts; PendingDays how long a request or offer
	// waits; CodeDays how long a share code can be used.
	ShareDays   int `json:"share_days"`
	PendingDays int `json:"pending_days"`
	CodeDays    int `json:"code_days"`
	// RequiredFeature is a subscriptions-api plan feature both businesses need ("" none); the demo
	// and platform owner bypass has every feature.
	RequiredFeature string `json:"required_feature"`
}

func defaults() Policy {
	var p Policy
	_ = json.Unmarshal([]byte(DefaultPolicy), &p)
	return p
}

// overlay lays the fields present in m over p.
func overlay(p Policy, m map[string]any) Policy {
	if m == nil {
		return p
	}
	b, err := json.Marshal(m)
	if err != nil {
		return p
	}
	_ = json.Unmarshal(b, &p)
	return p
}

func clamp(v, lo, hi, fallback int) int {
	if v < lo || v > hi {
		return fallback
	}
	return v
}

// normalise keeps every number within its bounds and the mode known.
func (p Policy) normalise() Policy {
	d := defaults()
	p.MaxPending = clamp(p.MaxPending, 1, 50, d.MaxPending)
	p.RequestsPerDay = clamp(p.RequestsPerDay, 1, 100, d.RequestsPerDay)
	p.ShareDays = clamp(p.ShareDays, 1, 365, d.ShareDays)
	p.PendingDays = clamp(p.PendingDays, 1, 60, d.PendingDays)
	p.CodeDays = clamp(p.CodeDays, 1, 60, d.CodeDays)
	if p.Mode != ModeOpen && p.Mode != ModeSimilar {
		p.Mode = ModePairs
	}
	p.RequiredFeature = strings.TrimSpace(p.RequiredFeature)
	return p
}

// LoadPolicy is the policy for one business: the platform's pair rules and feature, with the
// business's own switch and limits (tenant uuid.Nil reads the platform's alone). Sharing is on
// only when both the platform and the business leave it on.
func LoadPolicy(ctx context.Context, db *ent.Client, tenantID uuid.UUID) Policy {
	platform := overlay(defaults(), svcconfig.Object(ctx, db, uuid.Nil, PolicyKey)).normalise()
	if tenantID == uuid.Nil {
		return platform
	}
	mine := overlay(defaults(), svcconfig.Object(ctx, db, tenantID, PolicyKey)).normalise()
	mine.Enabled = platform.Enabled && mine.Enabled
	mine.Mode, mine.Pairs, mine.Similar, mine.RequiredFeature = platform.Mode, platform.Pairs, platform.Similar, platform.RequiredFeature
	return mine
}

// typed reports whether a business says what kind it is.
func typed(businessType string) bool {
	return businessType != "" && businessType != tenantmod.BusinessTypeGeneric
}

// alike reports whether two business types may share under ModeSimilar.
func (p Policy) alike(a, b string) bool {
	if !typed(a) || !typed(b) {
		return false
	}
	return a == b || slices.ContainsFunc(p.Similar, func(group string) bool {
		kinds := strings.Split(strings.ReplaceAll(strings.ToLower(group), " ", ""), ",")
		return slices.Contains(kinds, a) && slices.Contains(kinds, b)
	})
}

// PairAllowed reports whether the platform's rules let source share with target.
func (p Policy) PairAllowed(src, dst *ent.Tenant) bool {
	source, target := strings.ToLower(src.Slug), strings.ToLower(dst.Slug)
	if source == "" || target == "" || source == target {
		return false
	}
	if p.Mode == ModeOpen || p.Mode == ModeSimilar && p.alike(src.BusinessType, dst.BusinessType) {
		return true
	}
	return slices.ContainsFunc(p.Pairs, func(pair string) bool {
		s, t, ok := strings.Cut(strings.ToLower(strings.TrimSpace(pair)), ">")
		if !ok {
			return false
		}
		s, t = strings.TrimSpace(s), strings.TrimSpace(t)
		return (s == "*" || s == source) && (t == "*" || t == target)
	})
}
