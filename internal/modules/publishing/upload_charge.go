package publishing

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strings"

	authclient "github.com/Bengo-Hub/shared-auth-client"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/creativeasset"
	"github.com/bengobox/marketflow-api/internal/ent/publishjob"
	"github.com/bengobox/marketflow-api/internal/httpapi"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
)

// Posting an owner's own upload (owner, 2026-12-05). An uploaded video or premade poster is
// posted with the same caption, hashtags, best time and 9:16 copy as a Studio-made ad, and that
// work (the caption and hashtag writer, the reframe encode, the post itself) costs AI credits on a
// plan that does not include it: UploadPostRules.CreditsPerPlatform for each platform posted to
// (owner picked "1 credit per platform"). A plan whose features include
// UploadPostRules.IncludedFeature posts uploads free. Each platform is charged once per version
// (the idempotency key), so a repeat or a retried post is never charged twice.

// UploadPostKey is the service_config object, platform row with a tenant's fields over it:
// {"credits_per_platform": 1, "included_feature": "marketflow_upload_posting"}.
const UploadPostKey = "publishing.upload_post"

// UploadPostRules are the price of posting an upload and the plan feature that makes it free.
type UploadPostRules struct {
	CreditsPerPlatform int    `json:"credits_per_platform"`
	IncludedFeature    string `json:"included_feature"`
	// FallbackFeature decides while the plan catalogue does not list IncludedFeature yet (owner,
	// 2026-12-05, option C: marketflow_ai_pictures, which Lite and up have and Starter does not).
	FallbackFeature string `json:"fallback_feature"`
}

// DefaultUploadPostRules is the documented fallback while no config row is set.
var DefaultUploadPostRules = UploadPostRules{CreditsPerPlatform: 1, IncludedFeature: "marketflow_upload_posting",
	FallbackFeature: "marketflow_ai_pictures"}

// uploadPostRulesFrom reads the config object over the defaults; a price outside 0 to 100 keeps
// the default.
func uploadPostRulesFrom(obj map[string]any) UploadPostRules {
	r := DefaultUploadPostRules
	if f, ok := obj["credits_per_platform"].(float64); ok && f >= 0 && f <= 100 && f == math.Trunc(f) {
		r.CreditsPerPlatform = int(f)
	}
	if s, ok := obj["included_feature"].(string); ok && strings.TrimSpace(s) != "" {
		r.IncludedFeature = strings.TrimSpace(s)
	}
	if s, ok := obj["fallback_feature"].(string); ok {
		r.FallbackFeature = strings.TrimSpace(s) // "" turns the fallback off
	}
	return r
}

// planFeature is the feature that makes posting uploads free: the included feature, or the
// fallback while the catalogue does not list it (an unreadable catalogue keeps the included one).
func (c *UploadCharge) planFeature(ctx context.Context, r UploadPostRules) string {
	if c.InCatalog != nil && r.FallbackFeature != "" {
		if in, known := c.InCatalog(ctx, r.IncludedFeature); known && !in {
			return r.FallbackFeature
		}
	}
	return r.IncludedFeature
}

// UploadCharge prices and charges posting an upload. A nil *UploadCharge charges nothing.
type UploadCharge struct {
	DB *ent.Client
	// HasFeature answers whether the tenant's plan includes a feature (subscriptions client).
	HasFeature func(ctx context.Context, tenantID, feature string) bool
	// InCatalog reports whether the plan catalogue lists a feature (known false when unread).
	InCatalog func(ctx context.Context, feature string) (in, known bool)
	// Balance is the tenant's spendable AI credits (n -1 for no limit; known false when unread).
	Balance func(ctx context.Context, tenantID uuid.UUID) (n int, known bool)
	// Charge spends units under an idempotency key (marketflow-ai's internal charge route).
	Charge func(ctx context.Context, tid uuid.UUID, units int64, key, desc string) (bool, error)
	Logger *zap.Logger
}

// UploadPostQuote is what posting an upload costs. The Post dialog and the upload form show it.
type UploadPostQuote struct {
	CreditsPerPlatform int `json:"credits_per_platform"`
	// Included: the plan includes posting uploads, so nothing is charged.
	Included bool `json:"included"`
	// Platforms are the platforms still to be charged (one already posted to costs nothing again).
	Platforms []string `json:"platforms"`
	Credits   int      `json:"credits"`
	// Balance is the spendable AI credits, -1 when there is no limit or it could not be read.
	Balance int  `json:"balance"`
	Enough  bool `json:"enough"`
	// UpgradePath is where a plan that includes posting is chosen.
	UpgradePath string `json:"upgrade_path"`
}

// ErrUploadCreditsShort is a post of an upload refused because the AI credits do not cover it.
var ErrUploadCreditsShort = errors.New("not enough AI credits to post this upload")

// ErrCreditsUnchecked is a post refused because the credits could not be checked or spent now.
var ErrCreditsUnchecked = errors.New("AI credits could not be checked right now")

// IsUploadVersion reports a version made from an owner's upload (metadata.source).
func IsUploadVersion(v *ent.CreativeVersion) bool {
	if v == nil {
		return false
	}
	s, _ := v.Metadata["source"].(string)
	return s == "upload"
}

// mediaDeletedText is said when an upload's file was deleted after posting.
const mediaDeletedText = "Your upload was deleted after it was posted. Upload it again to post it somewhere else."

// uploadMediaDeleted reports an asset whose upload was deleted after posting
// (metadata.media_deleted_at on its version).
func uploadMediaDeleted(ctx context.Context, db *ent.Client, owner, assetID uuid.UUID) bool {
	a, err := db.CreativeAsset.Query().Where(creativeasset.IDEQ(assetID), creativeasset.TenantIDEQ(owner)).WithVersion().Only(ctx)
	if err != nil || a.Edges.Version == nil {
		return false
	}
	return versionMediaDeleted(a.Edges.Version)
}

// versionMediaDeleted reports a version whose upload was deleted after posting.
func versionMediaDeleted(v *ent.CreativeVersion) bool {
	s, _ := v.Metadata["media_deleted_at"].(string)
	return s != ""
}

// exempt reports a signed-in person never charged (platform owner, demo, subscription exempt).
func exempt(ctx context.Context) bool {
	c, ok := authclient.ClaimsFromContext(ctx)
	return ok && c != nil && !c.IsService && c.IsGatingExempt()
}

// Rules reads the tenant's upload post rules.
func (c *UploadCharge) Rules(ctx context.Context, tenantID uuid.UUID) UploadPostRules {
	return uploadPostRulesFrom(svcconfig.Object(ctx, c.DB, tenantID, UploadPostKey))
}

// Quote prices posting asset (of an uploaded version) to platforms for the tenant. Platforms the
// asset already has a post for were charged when that post was made and are left out.
func (c *UploadCharge) Quote(ctx context.Context, tenantID uuid.UUID, assetID *uuid.UUID, platforms []string) UploadPostQuote {
	rules := c.Rules(ctx, tenantID)
	q := UploadPostQuote{CreditsPerPlatform: rules.CreditsPerPlatform, Balance: -1, Enough: true, UpgradePath: "/settings/billing", Platforms: []string{}}
	if exempt(ctx) || rules.CreditsPerPlatform == 0 ||
		(c.HasFeature != nil && rules.IncludedFeature != "" && c.HasFeature(ctx, tenantID.String(), c.planFeature(ctx, rules))) {
		q.Included = true
		return q
	}
	charged := map[string]bool{}
	if assetID != nil {
		done, _ := c.DB.PublishJob.Query().Where(publishjob.TenantIDEQ(tenantID), publishjob.AssetIDEQ(*assetID)).
			Select(publishjob.FieldPlatform).Strings(ctx)
		for _, p := range done {
			charged[p] = true
		}
	}
	for _, p := range platforms {
		if p != "" && !charged[p] && !slices.Contains(q.Platforms, p) {
			q.Platforms = append(q.Platforms, p)
		}
	}
	q.Credits = len(q.Platforms) * rules.CreditsPerPlatform
	if c.Balance != nil {
		if n, known := c.Balance(ctx, tenantID); known {
			q.Balance = n
		}
	}
	q.Enough = q.Balance < 0 || q.Balance >= q.Credits
	return q
}

// Spend charges posting an upload's asset to platforms: nothing on a plan that includes it, else
// the quote's credits, one charge per platform keyed by version and platform. A known balance
// below the total refuses before anything is spent.
func (c *UploadCharge) Spend(ctx context.Context, tenantID, versionID, assetID uuid.UUID, platforms []string) (UploadPostQuote, error) {
	q := c.Quote(ctx, tenantID, &assetID, platforms)
	if q.Included || q.Credits == 0 {
		return q, nil
	}
	if !q.Enough {
		return q, ErrUploadCreditsShort
	}
	if c.Charge == nil {
		return q, nil // no credits service here (tests, local): nothing to spend through
	}
	for _, p := range q.Platforms {
		key := "upload_post:" + versionID.String() + ":" + p
		ok, err := c.Charge(ctx, tenantID, int64(q.CreditsPerPlatform), key, "Posting your upload to "+title(p))
		if err != nil {
			if c.Logger != nil {
				c.Logger.Warn("upload post charge failed", zap.String("tenant_id", tenantID.String()), zap.String("platform", p), zap.Error(err))
			}
			return q, ErrCreditsUnchecked
		}
		if !ok {
			return q, ErrUploadCreditsShort
		}
	}
	return q, nil
}

// creditsWord is "1 AI credit" or "n AI credits".
func creditsWord(n int) string {
	if n == 1 {
		return "1 AI credit"
	}
	return fmt.Sprintf("%d AI credits", n)
}

// writeUploadChargeRefusal answers a refused charge with a plain next step: 402 credits_exhausted
// (the UI's Buy AI credits prompt) with the numbers, or 503 credits_unavailable to try again.
func writeUploadChargeRefusal(w http.ResponseWriter, q UploadPostQuote, err error) {
	if errors.Is(err, ErrCreditsUnchecked) {
		httpapi.Error(w, http.StatusServiceUnavailable, "credits_unavailable",
			"We could not check your AI credits just now. Nothing was posted or charged; try again in a minute.", nil)
		return
	}
	msg := fmt.Sprintf("Posting your own upload costs %s for each platform on your plan, %s here. ", creditsWord(q.CreditsPerPlatform), creditsWord(q.Credits))
	if q.Balance >= 0 {
		msg += fmt.Sprintf("You have %s. ", creditsWord(q.Balance))
	}
	msg += "Buy AI credits, or choose a plan that includes posting, to post it."
	httpapi.Error(w, http.StatusPaymentRequired, "credits_exhausted", msg, map[string]any{
		"credits_needed": q.Credits, "credits_per_platform": q.CreditsPerPlatform, "balance": q.Balance,
		"upgrade_path": q.UpgradePath, "upgrade": true})
}

// chargeUpload charges posting an uploaded version's asset to the platforms, answering the refusal
// itself; false means stop. A version that is not an upload costs nothing here.
func (h *Handler) chargeUpload(w http.ResponseWriter, ctx context.Context, tid uuid.UUID, v *ent.CreativeVersion, assetID uuid.UUID, platforms []string) bool {
	if h.UploadCharge == nil || !IsUploadVersion(v) {
		return true
	}
	q, err := h.UploadCharge.Spend(ctx, tid, v.ID, assetID, platforms)
	if err != nil {
		writeUploadChargeRefusal(w, q, err)
		return false
	}
	return true
}

// UploadQuote handles GET /api/v1/publishing/upload-quote?version_id=&platforms=facebook,instagram:
// what posting an uploaded video or poster costs on the tenant's plan. Without version_id it is the
// plan's price only (the upload form shows it before anything is sent).
// @Summary What posting your own upload costs
// @Tags Publishing
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param version_id query string false "Version UUID"
// @Param platforms query string false "Comma separated platforms"
// @Success 200 {object} UploadPostQuote
// @Security bearerAuth
// @Router /publishing/upload-quote [get]
func (h *Handler) UploadQuote(w http.ResponseWriter, r *http.Request) {
	tid, ok := tenantOf(w, r)
	if !ok {
		return
	}
	var platforms []string
	for _, p := range strings.Split(r.URL.Query().Get("platforms"), ",") {
		if p = strings.TrimSpace(p); p != "" {
			if _, known := specs[p]; !known {
				httpapi.Error(w, http.StatusBadRequest, "invalid_request", "unknown platform "+p, nil)
				return
			}
			platforms = append(platforms, p)
		}
	}
	if h.UploadCharge == nil {
		httpapi.JSON(w, http.StatusOK, UploadPostQuote{Included: true, Balance: -1, Enough: true, Platforms: []string{}, UpgradePath: "/settings/billing"})
		return
	}
	var assetID *uuid.UUID
	if raw := r.URL.Query().Get("version_id"); raw != "" {
		vid, err := uuid.Parse(raw)
		if err != nil {
			httpapi.Error(w, http.StatusBadRequest, "invalid_request", "version_id must be a UUID", nil)
			return
		}
		owner, _, err := versionOwner(r.Context(), h.Store.DB, tid, vid)
		if err != nil {
			h.fail(w, err)
			return
		}
		if a, err := h.Store.DB.CreativeAsset.Query().
			Where(creativeasset.VersionIDEQ(vid), creativeasset.TenantIDEQ(owner), creativeasset.KindIn("video", "image")).
			Order(ent.Desc(creativeasset.FieldCreatedAt)).First(r.Context()); err == nil {
			assetID = &a.ID
		}
	}
	httpapi.JSON(w, http.StatusOK, h.UploadCharge.Quote(r.Context(), tid, assetID, platforms))
}
