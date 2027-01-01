package adcampaigns

import (
	"context"
	"errors"
	"strings"

	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/campaign"
	"github.com/bengobox/marketflow-api/internal/modules/adsmanager"

	"github.com/google/uuid"
)

// A boost whose launch is not finished. MarketFlow makes everything on Meta paused and switches it on
// only once Meta approved the ad and the money is there, so Meta calls it "paused" all that time, and
// for good when the launch failed. The list then said "The campaign is paused. Resume it here"
// (owner, 2026-12-28: "why is the campaign paused??"), though nobody had paused it and Resume would
// have switched on a campaign whose ad set and ad stay off.

// Errors of a resume that would run nothing.
var (
	ErrLaunchFailed = errors.New("this ad was never finished, so there is nothing to resume. Press Try again: MarketFlow carries on from where it stopped")
	ErrLaunching    = errors.New("MarketFlow is still setting up this ad. It starts by itself, there is nothing to resume")
)

// Fix codes of an unfinished launch.
const (
	codeLaunchFailed  = adsmanager.RemedyOther
	codeLaunchStopped = "LAUNCH_STOPPED"
	codeLaunchRunning = "LAUNCH_RUNNING"
)

// markLaunch shows a campaign whose MarketFlow launch is not finished for what it is: failed, being
// set up, or stopped by the owner before it started. A campaign that runs keeps its status, one that
// was only switched on in Ads Manager with no running ad in it does not run (inside.go).
func markLaunch(r *Row, c *ent.Campaign) {
	left := adsmanager.Unfinished(c)
	hollow := r.Status == StatusNotDelivering && len(r.Fixes) > 0 && (r.Fixes[0].Code == codeNoAds || r.Fixes[0].Code == codeAdsOff)
	if left == nil || r.Status != StatusPaused && r.Status != StatusInReview && r.Status != StatusFailed && !hollow {
		return
	}
	why := strings.TrimSpace(left.Why)
	var f Fix
	switch {
	case left.Failed:
		r.Status = StatusFailed
		f = launchFailed(left)
	case c.Status == adsmanager.CampaignPaused:
		r.Status = StatusPaused
		f = Fix{Code: codeLaunchStopped, Severity: sevBlocking, Title: "It was paused before it started",
			Fix: "Resume it: MarketFlow finishes setting it up, and it starts by itself once Meta approves it."}
	default:
		r.Status = StatusInReview
		f = launchStep(left.Stage)
		f.Code = codeLaunchRunning
		if why != "" {
			f.Fix += " The last try did not work, so MarketFlow repeats it: " + clip(why, 300)
		}
	}
	r.Fixes, r.StatusReasons, r.StatusCodes = []Fix{f}, []string{f.Title}, []string{f.Code}
	if f.Code == codeLaunchFailed && why != "" {
		r.StatusReasons = []string{f.Title + ". " + clip(why, 200)}
	}
}

// launchFailed says why an ad never started, the cause first (owner, 2026-12-30: a boost "failed to
// publish with no clear reason", while the reason stood at the end of the text), then the steps and the
// page they are done on.
func launchFailed(left *adsmanager.LaunchLeft) Fix {
	m := left.Remedy
	if m == nil {
		return Fix{Code: codeLaunchFailed, Severity: sevBlocking, Title: "This ad never started", Fix: "Nothing was spent. Start a new boost from the Studio."}
	}
	return Fix{Code: m.Code, Severity: sevBlocking, Title: "This ad never started. " + m.Title,
		Fix: m.Text, Steps: m.Steps, Links: m.Links, Said: m.Said}
}

// launchStep says what a running launch waits for.
func launchStep(stage string) Fix {
	switch stage {
	case adsmanager.StageReview:
		return Fix{Severity: sevInfo, Title: "Meta is reviewing the ad", Fix: "This usually takes less than a day. The ad starts by itself once Meta approves it."}
	case adsmanager.StageFunding:
		return Fix{Severity: sevBlocking, Title: "Approved, waiting for the ad money",
			Fix: "Add the money on Meta, or raise the ad account's spending limit when that is what is used up. The ad then starts by itself."}
	}
	return Fix{Severity: sevInfo, Title: "MarketFlow is setting up the ad", Fix: "This takes a few minutes. The ad then goes to Meta's review and starts by itself."}
}

// recordsOf are MarketFlow's own records of a platform campaign.
func (s *Service) recordsOf(ctx context.Context, tid uuid.UUID, platform, externalID string) []*ent.Campaign {
	locals, err := s.db.Campaign.Query().Where(campaign.TenantID(tid), campaign.PlatformEQ(platform)).Order(ent.Desc(campaign.FieldCreatedAt)).Limit(500).All(ctx)
	if err != nil {
		s.logger.Warn("campaign records", zap.Error(err))
	}
	var out []*ent.Campaign
	for _, c := range locals {
		if externalIDOf(c) == externalID {
			out = append(out, c)
		}
	}
	return out
}

// resumeLaunch handles a resume of a campaign whose launch is not finished: one the owner paused
// carries on, the others say what to do. handled is false for a campaign that went live.
func (s *Service) resumeLaunch(ctx context.Context, records []*ent.Campaign) (handled bool, err error) {
	for _, c := range records {
		switch left := adsmanager.Unfinished(c); {
		case left == nil:
		case left.Failed:
			return true, ErrLaunchFailed
		case c.Status == adsmanager.CampaignPaused:
			return true, adsmanager.ContinueLaunch(ctx, s.db, c.ID)
		default:
			return true, ErrLaunching
		}
	}
	return false, nil
}
