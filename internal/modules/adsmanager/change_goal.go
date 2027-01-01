package adsmanager

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	entsql "entgo.io/ent/dialect/sql"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/campaign"
	"github.com/bengobox/marketflow-api/internal/ent/creativeversion"
	"github.com/bengobox/marketflow-api/internal/httpapi"
	"github.com/bengobox/marketflow-api/internal/integrations/meta"
	"github.com/bengobox/marketflow-api/internal/platform/metalock"
)

// Changing what a Meta ad is for (owner, 2026-12-28: "allow changing the ad approach like currently it
// is engagement yet I intended for it to generate leads"). Meta fixes a campaign's objective when it is
// made, so another goal is another campaign there:
//
//   - an ad that is not live yet keeps its record, its video, budget and days; what Meta already made
//     for the old goal is removed (it was paused all along and spent nothing) and the launch starts
//     again;
//   - a live ad is boosted again with the budget and days it has left, through the same Boost handler
//     (quote, code, launch credits), and the old one is paused.

// GoalInput is the body of POST /ads/boosts/{id}/goal. Empty fields keep what the ad has.
type GoalInput struct {
	Objective string `json:"objective"` // leads | sales | whatsapp | traffic
	// Start launches the ad right away; without it an ad that was paused or stopped waits for Resume.
	Start          bool   `json:"start,omitempty"`
	Message        string `json:"message,omitempty"`
	PrivacyURL     string `json:"privacy_url,omitempty"`
	Link           string `json:"link,omitempty"`
	WhatsAppNumber string `json:"whatsapp_number,omitempty"`
	OTPID          string `json:"otp_id,omitempty"`
	OTPCode        string `json:"otp_code,omitempty"`
	// OverrideReason answers a compliance_review of a new message that allows it.
	OverrideReason string `json:"override_reason,omitempty"`
}

// ChangeGoal handles POST /api/v1/ads/boosts/{id}/goal.
// @Summary Change what a Meta ad is for
// @Tags Ads
// @Accept json
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param id path string true "Campaign UUID"
// @Param request body GoalInput true "The new goal"
// @Success 200 {object} map[string]interface{}
// @Failure 400 {object} httpapi.ErrorResponse
// @Failure 409 {object} httpapi.ErrorResponse
// @Security bearerAuth
// @Router /ads/boosts/{id}/goal [post]
func (h *Handler) ChangeGoal(w http.ResponseWriter, r *http.Request) {
	tid, c, l, ok := h.load(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	if h.Enabled != nil && !h.Enabled(ctx) {
		httpapi.Error(w, http.StatusConflict, "ads_disabled", "paid ads are not switched on yet", nil)
		return
	}
	if h.CanLaunch != nil && !h.CanLaunch(ctx, tid) {
		httpapi.Error(w, http.StatusForbidden, "forbidden", "only the account owner or an admin can change ads", nil)
		return
	}
	var in GoalInput
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&in); err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_body", "invalid json", nil)
		return
	}
	outcome := objectives[in.Objective]
	switch {
	case outcome == "":
		httpapi.Error(w, http.StatusBadRequest, "invalid_request", errGoal, nil)
		return
	case l.State.Stage == "" || c.Status == CampaignPending:
		httpapi.Error(w, http.StatusConflict, "not_a_boost", "only an ad MarketFlow launched can change its goal; make a new ad with the goal you want", nil)
		return
	case outcome == l.Plan.Objective:
		httpapi.Error(w, http.StatusConflict, "same_goal", "this ad already has that goal", nil)
		return
	case utf8.RuneCountInString(in.Message) > 2000:
		httpapi.Error(w, http.StatusBadRequest, "invalid_request", "the ad text is at most 2,000 characters", nil)
		return
	}
	extendDeadline(w, planDeadline) // Meta is asked several times
	p := l.Plan
	if why := h.aimAt(ctx, tid, c, &p, in, outcome); why != "" {
		httpapi.Error(w, http.StatusBadRequest, "invalid_request", why, nil)
		return
	}
	if outcome == outcomeLeads {
		page, err := h.account(ctx, tid, p.PageConnID, "facebook_page")
		if err != nil {
			httpapi.Error(w, http.StatusConflict, "not_connected", "reconnect the Facebook Page this ad runs as", nil)
			return
		}
		if terms := h.leadTerms(ctx, page); terms != nil && !*terms {
			leadTermsRequired(w)
			return
		}
	}
	acc, err := h.account(ctx, tid, p.AdAccountConnID, "meta_ad_account")
	if err != nil {
		httpapi.Error(w, http.StatusConflict, "not_connected", "reconnect the ad account to change this ad", nil)
		return
	}
	tok, err := h.token(ctx, acc)
	if err != nil {
		httpapi.Error(w, http.StatusConflict, "not_connected", "reconnect the ad account to change this ad", nil)
		return
	}
	if Unfinished(c) == nil {
		h.boostAgain(w, r, c, l, p, in, tok)
		return
	}
	// A new message is read like a new boost's; boostAgain goes through Boost, which does it itself.
	if p.Message != l.Plan.Message && !h.wordsPass(w, r, tid, c, p, in.OverrideReason) {
		return
	}

	// A closed browser does not stop the change between Meta and our record, and Meta's 30 seconds
	// between two changes of one campaign never outlast the answer.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), planDeadline-10*time.Second)
	defer cancel()
	// The old campaign was never switched on. One Meta does not remove now stays paused there and
	// spends nothing, so it does not stop the change; an account Facebook has locked does.
	if l.State.CampaignID != "" {
		if err := h.Meta.RemoveCampaign(ctx, tok, acc.ExternalID, l.State.CampaignID); err != nil {
			if meta.NeedsPerson(err) {
				h.noteLock(ctx, acc.ID, err)
				httpapi.Error(w, http.StatusConflict, "facebook_needs_you", needsOwner+err.Error(),
					map[string]any{"remedy": remedyFor(State{Error: needsOwner, Said: saidBy(err, "", time.Now())}, acc.ExternalID, "", true)})
				return
			}
			h.Logger.Warn("change goal: old campaign left on Meta, paused", zap.String("campaign", c.ID.String()),
				zap.String("meta_campaign", l.State.CampaignID), zap.Error(err))
			p.Replaced = append(p.Replaced, l.State.CampaignID)
		}
	}
	status := CampaignPaused
	if in.Start || c.Status == CampaignLaunching {
		status = CampaignLaunching
	}
	changed, err := saveGoal(ctx, h.DB, c, restarted(l, p, time.Now().UTC()), status)
	if err != nil {
		h.fail(w, err)
		return
	}
	if !changed {
		httpapi.Error(w, http.StatusConflict, "conflict", "this ad was changed a moment ago; open it again", nil)
		return
	}
	h.Logger.Info("meta ad goal changed", zap.String("campaign", c.ID.String()), zap.String("from", l.Plan.Objective), zap.String("to", outcome))
	h.get(w, r, c.ID)
}

// aimAt puts the new goal and what it needs on the plan, and says in words what is missing.
func (h *Handler) aimAt(ctx context.Context, tid uuid.UUID, c *ent.Campaign, p *storedPlan, in GoalInput, outcome string) string {
	p.Objective = outcome
	if s := strings.TrimSpace(in.Message); s != "" {
		p.Message = s
	}
	if s := strings.TrimSpace(in.WhatsAppNumber); s != "" {
		p.WhatsAppNumber = s
	}
	if s := strings.TrimSpace(in.Link); s != "" {
		p.Link = s
	}
	if outcome != outcomeTraffic {
		p.Dynamic = false // Meta mixes hooks and videos on website ads only
	}
	switch outcome {
	case outcomeLeads:
		if s := strings.TrimSpace(in.PrivacyURL); s != "" {
			p.PrivacyURL = s
		}
		if p.PrivacyURL == "" && h.PrivacyURL != nil {
			if t, err := h.DB.Tenant.Get(ctx, tid); err == nil {
				p.PrivacyURL = h.PrivacyURL(t)
			}
		}
		return formProblem(nil, p.PrivacyURL)
	case outcomeTraffic:
		if p.Link == "" && c.CreativeVersionID != nil {
			if v, err := h.DB.CreativeVersion.Query().Where(creativeversion.IDEQ(*c.CreativeVersionID), creativeversion.TenantIDEQ(tid)).Only(ctx); err == nil {
				p.Link = h.boostLink(ctx, v)
			}
		}
		if !strings.HasPrefix(p.Link, "https://") {
			return "a link ad needs an https link"
		}
	}
	return ""
}

// noteLock keeps what Meta's answer to a change says about Facebook's lock on the ad account.
func (h *Handler) noteLock(ctx context.Context, account uuid.UUID, answer error) {
	if err := metalock.Note(ctx, h.DB, account, answer); err != nil {
		h.Logger.Warn("Facebook's lock not kept", zap.String("account", account.String()), zap.Error(err))
	}
}

// restarted is a launch that starts again with plan p: the video a creative was already made with is
// kept, the days are kept, and a start that has passed moves to now.
func restarted(l stored, p storedPlan, now time.Time) stored {
	st := State{Stage: StageCampaign, PaidOK: l.State.PaidOK}
	if l.State.CreativeID != "" {
		st.VideoID = l.State.VideoID
	}
	length := p.End.Sub(p.Start)
	if p.Start.Before(now) {
		p.Start = now.Add(10 * time.Minute)
	}
	if !p.End.IsZero() && p.End.Before(p.Start.Add(length)) {
		p.End = p.Start.Add(length)
	}
	return stored{Plan: p, State: st, Round: l.Round + 1}
}

// saveGoal stores a launch that starts again, unless somebody changed the ad since it was read. A save
// the worker had already begun for the old goal is refused by its round (SaveLaunch).
func saveGoal(ctx context.Context, db *ent.Client, c *ent.Campaign, l stored, status string) (bool, error) {
	b, err := json.Marshal(map[string]any{"launch": l})
	if err != nil {
		return false, err
	}
	name := c.Name
	if was, is := boostGoals[goalOf(launchOf(c).Plan.Objective)], boostGoals[goalOf(l.Plan.Objective)]; was != "" {
		name = strings.Replace(name, " · "+was+" · ", " · "+is+" · ", 1)
	}
	u := db.Campaign.Update().
		Where(campaign.IDEQ(c.ID), campaign.StatusIn(CampaignLaunching, CampaignPaused, CampaignFailed), inRound(l.Round-1)).
		SetStatus(status).SetName(name).SetStartDate(l.Plan.Start).
		ClearMetaCampaignID().ClearMetaAdsetID().ClearMetaAdID().
		Modify(func(ub *entsql.UpdateBuilder) {
			ub.Set(campaign.FieldMetadata, entsql.ExprFunc(func(bd *entsql.Builder) {
				bd.WriteString("COALESCE(" + campaign.FieldMetadata + ", '{}'::jsonb) || ")
				bd.Arg(string(b))
				bd.WriteString("::jsonb")
			}))
		})
	if !l.Plan.End.IsZero() {
		u.SetEndDate(l.Plan.End)
	}
	n, err := u.Save(ctx)
	return n > 0, err
}

// inRound matches a campaign whose launch is in this round (stored.Round).
func inRound(n int) func(*entsql.Selector) {
	return func(s *entsql.Selector) {
		s.Where(entsql.P(func(b *entsql.Builder) {
			b.WriteString("COALESCE((" + s.C(campaign.FieldMetadata) + "->'launch'->>'round')::int, 0) = ")
			b.Arg(n)
		}))
	}
}

// boostAgain is ChangeGoal for an ad that is live (or was): a new boost of the same video with the
// budget and days that are left. Its answer is the Boost handler's own; the old ad is paused once the
// new one is made, so the two never spend together.
func (h *Handler) boostAgain(w http.ResponseWriter, r *http.Request, c *ent.Campaign, l stored, p storedPlan, in GoalInput, tok string) {
	ctx := r.Context()
	spent, _, err := h.Meta.LifetimeSpend(ctx, tok, l.State.CampaignID)
	if err != nil {
		httpapi.Error(w, http.StatusBadGateway, "meta_unreadable", "Meta did not say how much this ad has spent, so nothing was changed; try again shortly", nil)
		return
	}
	next, why := leftOver(p, spent, time.Now().UTC())
	if why != "" {
		httpapi.Error(w, http.StatusConflict, "nothing_left", why, nil)
		return
	}
	next.Objective, next.OTPID, next.OTPCode = in.Objective, strings.TrimSpace(in.OTPID), strings.TrimSpace(in.OTPCode)
	next.OverrideReason = in.OverrideReason
	body, err := json.Marshal(next)
	if err != nil {
		h.fail(w, err)
		return
	}
	r2 := r.Clone(ctx)
	r2.Body, r2.ContentLength = io.NopCloser(bytes.NewReader(body)), int64(len(body))
	rec := &recorder{header: http.Header{}}
	h.Boost(rec, r2)
	if rec.code == http.StatusCreated && c.Status == CampaignActive {
		if err := h.pauseReplaced(ctx, c, l, tok); err != nil {
			h.Logger.Error("change goal: the old ad still runs", zap.String("campaign", c.ID.String()), zap.Error(err))
			var made map[string]any
			if json.Unmarshal(rec.body.Bytes(), &made) == nil {
				made["warning"] = "The new ad is made, but Meta did not pause the old one: pause it now. Meta said: " + err.Error()
				httpapi.JSON(w, http.StatusCreated, made)
				return
			}
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(rec.code)
	_, _ = w.Write(rec.body.Bytes())
}

func (h *Handler) pauseReplaced(ctx context.Context, c *ent.Campaign, l stored, tok string) error {
	if err := h.Meta.SetStatus(ctx, tok, l.State.CampaignID, "PAUSED"); err != nil {
		return err
	}
	_, err := h.DB.Campaign.Update().Where(campaign.IDEQ(c.ID), campaign.StatusEQ(CampaignActive)).SetStatus(CampaignPaused).Save(ctx)
	if err != nil {
		return errors.New("paused on Meta, not marked paused here")
	}
	return nil
}

// leftOver is the same boost with what is left of its budget and days, or why there is nothing left.
func leftOver(p storedPlan, spent float64, now time.Time) (BoostInput, string) {
	in := BoostInput{QuoteInput: QuoteInput{AdAccountConnID: p.AdAccountConnID, BudgetMode: p.BudgetMode, Days: p.Days},
		PageConnID: p.PageConnID, AssetID: p.AssetID, ExtraAssetIDs: p.ExtraAssetIDs, Countries: p.Countries, Cities: p.Cities,
		AgeMin: p.AgeMin, AgeMax: p.AgeMax, Message: p.Message, Headline: p.Headline, Description: p.Description, Link: p.Link,
		WhatsAppNumber: p.WhatsAppNumber, Welcome: p.Welcome, PrivacyURL: p.PrivacyURL, Interests: p.Interests}
	if !p.End.IsZero() {
		if !p.End.After(now) {
			return in, "this ad has ended; boost the video again with the goal you want"
		}
		from := now
		if p.Start.After(now) {
			from = p.Start
		}
		in.Days = max(int(math.Ceil(p.End.Sub(from).Hours()/24)), MinDays)
	}
	if p.BudgetMode == BudgetDaily {
		in.Budget, in.NoEndDate, in.ConfirmNoEnd = p.DailyBudget, p.End.IsZero(), p.End.IsZero()
		return in, ""
	}
	if in.Budget = p.Budget - int64(math.Ceil(spent)); in.Budget <= 0 {
		return in, fmt.Sprintf("this ad has spent its whole budget (%s); boost the video again with the goal you want", money(p.Budget, p.Currency))
	}
	return in, ""
}
