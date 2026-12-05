package creative

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"entgo.io/ent/dialect/sql"
	"entgo.io/ent/dialect/sql/sqljson"
	authclient "github.com/Bengo-Hub/shared-auth-client"
	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent/creativeversion"
	"github.com/bengobox/marketflow-api/internal/httpapi"
)

// The Studio tools by plan (owner, 2026-12-03; subscriptions-api cmd/seed plans_marketflow.go
// marketflowStudioFeatures): remixing an ad on every plan, a number a month (ad_remix_monthly:
// Starter 3, Lite 20, Growth 60, Pro and Business unlimited), ad tactics from Lite and the teaser
// series from Growth. AI help in the Studio keeps sharing chat_turns_daily, so it has no gate here.
const (
	FeatureAdRemix      = "marketflow_ad_remix"
	FeatureAdTactics    = "marketflow_ad_tactics"
	FeatureTeaserSeries = "marketflow_teaser_series"
	LimitAdRemixMonthly = "ad_remix_monthly"
)

// studioFeatureWords is what a refused Studio tool is called in the refusal.
var studioFeatureWords = map[string]string{
	FeatureAdRemix:      "remixing an ad",
	FeatureAdTactics:    "ad tactics",
	FeatureTeaserSeries: "teaser series",
}

// StudioGate holds the Studio tools to the tenant's plan. Every check lets the request through
// when it cannot be sure: an unread plan, a code no plan in the catalogue lists yet (an older
// catalogue before the seed ran: NewFeaturesPending and NewFeatureGate), a plan without the limit
// key, or a failed count.
type StudioGate struct {
	// Limit is subscriptions StrictLimit: n (-1 unlimited), whether the plan sets the key, and
	// whether the snapshot could be read.
	Limit func(ctx context.Context, tenantID, key string) (n int, has, known bool)
	// PeriodStart is the start of the tenant's billing period; ok false counts from the first of
	// the calendar month (UTC).
	PeriodStart func(ctx context.Context, tenantID string) (time.Time, bool)
	// Exempt reports a tenant that keeps every tool whatever its plan (the platform owner's tenant
	// and demo tenants: adtier.ExemptTenants), for a service key acting for it.
	Exempt func(ctx context.Context, tenantID uuid.UUID) bool
}

// WithStudioGate turns on the Studio tools' plan gate. The feature answer itself is the video
// gate's (WithFeatureCheck), so both read the same entitlement snapshot.
func (s *Service) WithStudioGate(g *StudioGate) *Service {
	s.studio = g
	return s
}

// RemixLimitError is a remix past the plan's monthly count.
type RemixLimitError struct{ Limit, Used int }

// ErrRemixLimit matches a *RemixLimitError with errors.Is.
var ErrRemixLimit = errors.New("remix limit reached")

func (e *RemixLimitError) Error() string {
	return fmt.Sprintf("Your plan includes %d ad remixes a month and you have used them. Upgrade for more, or make this ad without the remix.", e.Limit)
}

func (e *RemixLimitError) Is(target error) bool { return target == ErrRemixLimit }

// writeRemixLimit answers a remix past the monthly count with the 402 usage_limit_exceeded body
// the PlanGate uses, which the UI's limit-reached prompt reads.
func writeRemixLimit(w http.ResponseWriter, err error) bool {
	var se *StoryLimitError
	if errors.As(err, &se) {
		httpapi.JSON(w, http.StatusPaymentRequired, map[string]any{
			"code": "usage_limit_exceeded", "error": se.Error(), "metric": LimitStoryEpisodesMonthly,
			"limit": se.Limit, "used": se.Used, "upgrade": true, "upgrade_path": planUpgradePath,
		})
		return true
	}
	var le *RemixLimitError
	if !errors.As(err, &le) {
		return false
	}
	httpapi.JSON(w, http.StatusPaymentRequired, map[string]any{
		"code": "usage_limit_exceeded", "error": le.Error(), "metric": LimitAdRemixMonthly,
		"limit": le.Limit, "used": le.Used, "upgrade": true, "upgrade_path": planUpgradePath,
	})
	return true
}

// studioExempt is a caller or tenant that keeps every Studio tool: a signed-in person whose
// claims are gating exempt, or a tenant the gate marks exempt (the platform owner's).
func (s *Service) studioExempt(ctx context.Context, tenantID uuid.UUID) bool {
	if c, ok := authclient.ClaimsFromContext(ctx); ok && c != nil && !c.IsService && c.IsGatingExempt() {
		return true
	}
	return s.studio != nil && s.studio.Exempt != nil && s.studio.Exempt(ctx, tenantID)
}

// CheckStudioFeature returns a *NotInPlanError when the tenant's plan lacks a Studio tool.
func (s *Service) CheckStudioFeature(ctx context.Context, tenantID uuid.UUID, feature string) error {
	if s.studio == nil || feature == "" || s.studioExempt(ctx, tenantID) {
		return nil
	}
	// The feature check (NewFeatureGate) allows the code while no plan in the catalogue lists it.
	return s.CheckVideoFeature(ctx, tenantID, feature)
}

// checkStudioInput refuses tactics and a remix the plan does not include, and a remix past the
// monthly count. Run before any paid work is queued.
func (s *Service) checkStudioInput(ctx context.Context, tenantID uuid.UUID, tactics []string, remix map[string]any) error {
	if len(tactics) > 0 {
		if err := s.CheckStudioFeature(ctx, tenantID, FeatureAdTactics); err != nil {
			return err
		}
	}
	if remix == nil {
		return nil
	}
	if err := s.CheckStudioFeature(ctx, tenantID, FeatureAdRemix); err != nil {
		return err
	}
	return s.checkRemixRoom(ctx, tenantID)
}

// checkRemixRoom refuses a remix when the tenant has made ad_remix_monthly remixes this period.
func (s *Service) checkRemixRoom(ctx context.Context, tenantID uuid.UUID) error {
	if s.studio == nil || s.studio.Limit == nil || s.studioExempt(ctx, tenantID) {
		return nil
	}
	n, has, known := s.studio.Limit(ctx, tenantID.String(), LimitAdRemixMonthly)
	if !known || !has || n < 0 {
		return nil
	}
	used, err := s.RemixesUsed(ctx, tenantID)
	if err != nil {
		s.logger.Warn("remix count failed, allowing")
		return nil
	}
	if used < n {
		return nil
	}
	return &RemixLimitError{Limit: n, Used: used}
}

// remixPeriodStart is where this month's remixes are counted from.
func (s *Service) remixPeriodStart(ctx context.Context, tenantID uuid.UUID) time.Time {
	if s.studio != nil && s.studio.PeriodStart != nil {
		if at, ok := s.studio.PeriodStart(ctx, tenantID.String()); ok {
			// A yearly period would never reset a monthly count: step it to this month.
			now := s.nowFn().UTC()
			for at.AddDate(0, 1, 0).Before(now) {
				at = at.AddDate(0, 1, 0)
			}
			return at
		}
	}
	now := s.nowFn().UTC()
	return time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
}

// RemixesUsed counts the versions made with a remix since the period started. A version deleted
// for good leaves the count, so deleting an unwanted remix gives the slot back.
func (s *Service) RemixesUsed(ctx context.Context, tenantID uuid.UUID) (int, error) {
	return s.db.CreativeVersion.Query().
		Where(creativeversion.TenantIDEQ(tenantID),
			creativeversion.CreatedAtGTE(s.remixPeriodStart(ctx, tenantID)),
			func(sel *sql.Selector) {
				// A ready style from a resource pool is free (metadata.remix_source, resource_pool.go).
				sel.Where(sql.And(sqljson.HasKey(creativeversion.FieldMetadata, sqljson.Path(metaRemix)),
					sql.Not(sqljson.HasKey(creativeversion.FieldMetadata, sqljson.Path(metaRemixSource)))))
			}).
		Count(ctx)
}
