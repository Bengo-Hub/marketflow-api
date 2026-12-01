package adsetup

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	entsql "entgo.io/ent/dialect/sql"
	"entgo.io/ent/dialect/sql/sqljson"
	"github.com/Bengo-Hub/httpware"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/auditlog"
	"github.com/bengobox/marketflow-api/internal/ent/connectedaccount"
	"github.com/bengobox/marketflow-api/internal/ent/predicate"
	"github.com/bengobox/marketflow-api/internal/integrations/google"
	"github.com/bengobox/marketflow-api/internal/modules/googleads"
	"github.com/bengobox/marketflow-api/internal/platform/adtier"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
)

// The auto-optimiser (owner, 2026-11-30): free improvements apply on their own, are logged and can
// be undone; anything that changes spend waits for the owner's approval. A worker checks each
// connected Google Ads account once per interval (a cross-replica claim per account and period,
// a backoff after failures, a bounded number of accounts per tick and a time budget per account)
// and:
//   - fills each running Performance Max asset group towards Google's advice for a strong group
//     (11 headlines, 3 long headlines, 4 descriptions, 1 video) with texts marketflow-ai's free
//     writer drafts from the brand context, market research, knowledge base and honest angles,
//     the business's own service names, and its own YouTube videos;
//   - opts the campaign in to Google's own asset automation (text from the final URL, enhanced
//     videos and images) where it was opted out;
//   - applies Google's free asset recommendations (sitelinks, callouts) and lists every other
//     recommendation for approval, those that change spend marked so.
// Every change is a row in the audit log (event ads.optimise) the campaign page shows with Undo.
// A change that was undone, dismissed or refused is never tried again for the same key, so the
// job cannot loop. Pictures are never added on their own: only the owner may say a picture may
// be used in ads (people in it, rights), so they stay a one-tap fix in the setup assistant.
// Meta and TikTok: MarketFlow opts its own new Meta ads in to Advantage+ creative features at
// creation (meta.CreativeInput.Features) and leaves placements automatic; neither platform lets an
// existing ad change its creative automation without making a new ad, and MarketFlow makes no
// TikTok ad groups yet, so the job changes nothing there.

// EventOptimise is the audit log event of every auto-optimiser change.
const EventOptimise = "ads.optimise"

// Change statuses.
const (
	ChangeApplied   = "applied"
	ChangeUndone    = "undone"
	ChangeFailed    = "failed"
	ChangePending   = "pending" // waits for the owner's approval
	ChangeApproved  = "approved"
	ChangeDismissed = "dismissed"
	ChangeExpired   = "expired" // Google no longer proposes it
	// ChangeManual is a change only the owner can make, in Google Ads; MarketFlow never tries the
	// API write again for it (the asset group sends clicks to a linked Business Profile).
	ChangeManual = "manual"
)

// Change kinds.
const (
	KindGroupAssets    = "google_assets"
	KindAutomation     = "google_automation"
	KindRecAssets      = "google_recommendation_assets"
	KindRecommendation = "google_recommendation"
	// KindBudget and KindBudgetReached are campaign budget changes and limit pauses on any
	// platform (adcampaigns budget.go); the campaign page's budget card shows them, so the
	// optimiser's list leaves them out.
	KindBudget        = "budget"
	KindBudgetReached = "budget_reached"
)

// Service config keys (platform row, tenant row over it).
const (
	KeyAutoOptimise    = "ads.auto_optimise"                        // on (default) or off
	KeyAutoInterval    = "ads.auto_optimise.interval"               // default 24h, 6h to 7 days
	KeyAutoMaxAccounts = "ads.auto_optimise.max_accounts"           // per tick, default 50
	KeyAutoAutomation  = "ads.auto_optimise.google_automation"      // on (default) or off
	KeyAutoRecommend   = "ads.auto_optimise.google_recommendations" // on (default) or off
	KeyAutoAssets      = "ads.auto_optimise.google_assets"          // on (default) or off
)

// autoTargets is how many of each kind a strong asset group holds (Google's advice, read
// 2026-11-29: 11 headlines, 2 to 5 long headlines, 4 descriptions, a video of your own).
var autoTargets = map[string]int{"HEADLINE": 11, "LONG_HEADLINE": 3, "DESCRIPTION": 4, "YOUTUBE_VIDEO": 1}

// aiField is marketflow-ai's field for each text kind (team/field_suggest.go).
var aiField = map[string]string{"HEADLINE": "ad_headline", "LONG_HEADLINE": "ad_long_headline", "DESCRIPTION": "ad_description"}

// automationTypes are the asset automation types the optimiser opts a campaign in to (owner,
// 2026-12-01: everything Google can generate, on every campaign). A type the campaign does not
// list yet is added as opted in. Final URL expansion is left out on purpose: it sends clicks to
// other pages of the site, and the owner turned it off so clicks reach the lead page (2026-11-30,
// auto_lead.go).
var automationTypes = []string{"TEXT_ASSET_AUTOMATION", "GENERATE_ENHANCED_YOUTUBE_VIDEOS", "GENERATE_IMAGE_ENHANCEMENT",
	"GENERATE_IMAGE_EXTRACTION", "AUTOMATED_VIDEO_CRAWL"}

// freeRecs are recommendations applied on their own: they add assets to one campaign, which the
// optimiser can find and remove again.
var freeRecs = map[string]bool{"SITELINK_ASSET": true, "CALLOUT_ASSET": true}

// spendRecs change budgets, bids, keywords or where ads run, so they change what is spent.
var spendRecs = map[string]bool{
	"CAMPAIGN_BUDGET": true, "FORECASTING_CAMPAIGN_BUDGET": true, "MOVE_UNUSED_BUDGET": true, "MARGINAL_ROI_CAMPAIGN_BUDGET": true,
	"TARGET_CPA_OPT_IN": true, "TARGET_ROAS_OPT_IN": true, "MAXIMIZE_CONVERSIONS_OPT_IN": true, "MAXIMIZE_CONVERSION_VALUE_OPT_IN": true,
	"ENHANCED_CPC_OPT_IN": true, "MAXIMIZE_CLICKS_OPT_IN": true, "SET_TARGET_CPA": true, "SET_TARGET_ROAS": true,
	"RAISE_TARGET_CPA": true, "LOWER_TARGET_ROAS": true, "FORECASTING_SET_TARGET_CPA": true, "FORECASTING_SET_TARGET_ROAS": true,
	"RAISE_TARGET_CPA_BID_TOO_LOW": true, "KEYWORD": true, "USE_BROAD_MATCH_KEYWORD": true, "KEYWORD_MATCH_TYPE": true,
	"SEARCH_PARTNERS_OPT_IN": true, "DISPLAY_EXPANSION_OPT_IN": true, "PERFORMANCE_MAX_OPT_IN": true, "PERFORMANCE_MAX_FINAL_URL_OPT_IN": true,
	"UPGRADE_LOCAL_CAMPAIGN_TO_PERFORMANCE_MAX": true, "UPGRADE_SMART_SHOPPING_CAMPAIGN_TO_PERFORMANCE_MAX": true,
	"MIGRATE_DYNAMIC_SEARCH_ADS_CAMPAIGN_TO_PERFORMANCE_MAX": true, "CUSTOM_AUDIENCE_OPT_IN": true,
}

// noSpendRecs add or change ads and assets only. Every other type, a new one included, is shown
// as changing spend: the safe side when Google adds a type MarketFlow does not know yet.
var noSpendRecs = map[string]bool{"SITELINK_ASSET": true, "CALLOUT_ASSET": true, "CALL_ASSET": true, "LEAD_FORM_ASSET": true,
	"RESPONSIVE_SEARCH_AD_ASSET": true, "RESPONSIVE_SEARCH_AD_IMPROVE_AD_STRENGTH": true, "RESPONSIVE_SEARCH_AD": true,
	"IMPROVE_DEMAND_GEN_AD_STRENGTH": true, "OPTIMIZE_AD_ROTATION": true, "TEXT_AD": true}

// changesSpend reports a recommendation that changes what is spent.
func changesSpend(t string) bool { return spendRecs[t] || !noSpendRecs[t] }

// skippedRecs are left out of the approval list: the optimiser does their job itself.
var skippedRecs = map[string]bool{"IMPROVE_PERFORMANCE_MAX_AD_STRENGTH": true}

// Change is one row of the optimiser's log.
type Change struct {
	ID           string         `json:"id"`
	At           time.Time      `json:"at"`
	Platform     string         `json:"platform"`
	AccountID    string         `json:"connected_account_id"`
	CampaignID   string         `json:"campaign_id,omitempty"`
	CampaignName string         `json:"campaign_name,omitempty"`
	Kind         string         `json:"kind"`
	Key          string         `json:"key"`
	Title        string         `json:"title"`
	Points       []string       `json:"points,omitempty"`
	Spend        bool           `json:"changes_spend"`
	Status       string         `json:"status"`
	Error        string         `json:"error,omitempty"`
	CanUndo      bool           `json:"can_undo"`
	By           string         `json:"by,omitempty"`
	Undo         map[string]any `json:"undo,omitempty"`
	// LastAt is when this change was last tried (At is when it was first logged).
	LastAt *time.Time `json:"last_at,omitempty"`
	// Attempts are the earlier tries of the same change, newest first: one record per key on the
	// campaign page, with the failures that came before folded under it.
	Attempts []Attempt `json:"attempts,omitempty"`
	// AssetGroupID names the asset group a change is about, when it is about one.
	AssetGroupID string `json:"asset_group_id,omitempty"`
	// Steps and Links are what the owner does in Google Ads when MarketFlow cannot (status manual,
	// or a refusal only the owner can clear); the links open the exact page in the right account.
	Steps []string `json:"steps,omitempty"`
	Links []Link   `json:"links,omitempty"`
	// ApproveLabel names what Approve does on a manual step that MarketFlow can also do once the
	// owner approves (a replacement asset group); empty when Approve does not apply.
	ApproveLabel string `json:"approve_label,omitempty"`
	// Group is the issue the record stands for on the campaign page (issueKey), set by the log.
	Group string `json:"group,omitempty"`
	// Media are pictures (URL) or videos (Label) the change is about, shown as a strip on the card.
	Media []Media `json:"media,omitempty"`
}

// Media is one picture or video on a change's card.
type Media struct {
	URL   string `json:"url,omitempty"`
	Label string `json:"label,omitempty"`
}

// Attempt is one earlier try of a change.
type Attempt struct {
	At     time.Time `json:"at"`
	Status string    `json:"status"`
	Error  string    `json:"error,omitempty"`
}

// maxAttempts bounds the history kept on one record.
const maxAttempts = 10

// when is the time of the change's latest try.
func (c Change) when() time.Time {
	if c.LastAt != nil && !c.LastAt.IsZero() {
		return *c.LastAt
	}
	return c.At
}

// foldAttempt puts an earlier try in front of the history, newest first, at most maxAttempts.
func foldAttempt(list []Attempt, a Attempt) []Attempt {
	out := append([]Attempt{a}, list...)
	slices.SortStableFunc(out, func(x, y Attempt) int { return y.At.Compare(x.At) })
	if len(out) > maxAttempts {
		out = out[:maxAttempts]
	}
	return out
}

// retried reports a status whose next try updates the same record instead of adding one.
func retried(status string) bool { return status == ChangeFailed || status == ChangeManual }

func (c Change) payload() map[string]any {
	b, _ := json.Marshal(c)
	var m map[string]any
	_ = json.Unmarshal(b, &m)
	delete(m, "id")
	return m
}

func changeOf(row *ent.AuditLog) Change {
	b, _ := json.Marshal(row.Payload)
	var c Change
	_ = json.Unmarshal(b, &c)
	c.ID, c.At = row.ID.String(), row.OccurredAt
	c.CanUndo = c.Status == ChangeApplied && len(c.Undo) > 0
	return c
}

// AutoOptimiser runs the free fixes for every connected Google Ads account.
type AutoOptimiser struct {
	H *Handler
	// AIURL and AIKey reach marketflow-ai's free writer; empty uses the business's own words only.
	AIURL, AIKey string
	HTTP         *http.Client
	// Claim takes an account's run for a period across replicas (sharedcache.ClaimOnce).
	Claim func(ctx context.Context, key string, ttl time.Duration) bool
	// LeadPage is the tenant's newest published lead page link ("" without one); WebhookBase is
	// the public API base Google posts lead form leads to.
	LeadPage    func(ctx context.Context, t *ent.Tenant) string
	WebhookBase string
	// Portal is where lead and booking pages are served (/f/{slug}, /book/{slug}).
	Portal string
	Now    func() time.Time
	Logger *zap.Logger
}

// accountBudget bounds one account's run.
const accountBudget = 3 * time.Minute

// Run checks hourly; each account runs once per interval.
func (o *AutoOptimiser) Run(ctx context.Context) {
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	for {
		o.tick(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (o *AutoOptimiser) now() time.Time {
	if o.Now != nil {
		return o.Now()
	}
	return time.Now()
}

func on(ctx context.Context, db *ent.Client, tid uuid.UUID, key string) bool {
	return !strings.EqualFold(strings.TrimSpace(svcconfig.Value(ctx, db, tid, key)), "off")
}

func (o *AutoOptimiser) tick(ctx context.Context) {
	db := o.H.DB
	if !on(ctx, db, uuid.Nil, KeyAutoOptimise) {
		return
	}
	limit := 50
	if n, err := strconv.Atoi(strings.TrimSpace(svcconfig.Value(ctx, db, uuid.Nil, KeyAutoMaxAccounts))); err == nil && n >= 1 && n <= 500 {
		limit = n
	}
	rows, err := db.ConnectedAccount.Query().
		Where(connectedaccount.AccountTypeEQ(typeGoogle), connectedaccount.StatusEQ("active")).
		Order(ent.Asc(connectedaccount.FieldID)).Limit(500).All(ctx)
	if err != nil {
		o.Logger.Warn("auto-optimiser: accounts", zap.Error(err))
		return
	}
	ran := 0
	for _, a := range rows {
		if ran >= limit || ctx.Err() != nil {
			return
		}
		if !on(ctx, db, a.TenantID, KeyAutoOptimise) || o.backingOff(a) {
			continue
		}
		every := svcconfig.Duration(ctx, db, a.TenantID, KeyAutoInterval, 24*time.Hour, 6*time.Hour, 7*24*time.Hour)
		period := o.now().UTC().Unix() / int64(every.Seconds())
		if o.Claim != nil && !o.Claim(ctx, fmt.Sprintf("marketflow:ads-autoopt:%s:%d", a.ID, period), every) {
			continue
		}
		ran++
		actx, cancel := context.WithTimeout(ctx, accountBudget)
		err := o.RunAccount(actx, a)
		cancel()
		o.recordRun(ctx, a, every, err)
	}
}

// autoMeta is the account metadata key holding the optimiser's run state.
const autoMeta = "auto_optimise"

func (o *AutoOptimiser) backingOff(a *ent.ConnectedAccount) bool {
	m, _ := a.Metadata[autoMeta].(map[string]any)
	s, _ := m["next_at"].(string)
	t, err := time.Parse(time.RFC3339, s)
	return err == nil && o.now().Before(t)
}

// recordRun keeps the last run and, after a failure, waits 2, 4, 8... intervals (at most 7 days).
func (o *AutoOptimiser) recordRun(ctx context.Context, a *ent.ConnectedAccount, every time.Duration, err error) {
	m, _ := a.Metadata[autoMeta].(map[string]any)
	failures := 0
	if f, ok := m["failures"].(float64); ok {
		failures = int(f)
	}
	state := map[string]any{"last_run": o.now().UTC().Format(time.RFC3339), "failures": 0}
	if err != nil {
		failures++
		wait := time.Duration(math.Min(float64(every)*math.Pow(2, float64(failures)), float64(7*24*time.Hour)))
		state = map[string]any{"last_run": o.now().UTC().Format(time.RFC3339), "failures": failures,
			"next_at": o.now().Add(wait).UTC().Format(time.RFC3339), "error": safeErr(err)}
		o.Logger.Warn("auto-optimiser: account failed", zap.String("account", a.ID.String()), zap.Int("failures", failures), zap.Error(err))
	}
	if perr := googleads.PatchMetadata(ctx, o.H.DB, a.ID, map[string]any{autoMeta: state}); perr != nil {
		o.Logger.Debug("auto-optimiser: run state not kept", zap.Error(perr))
	}
}

// googleAds is the account's Google Ads client, as the checklist builds it.
func (h *Handler) googleAds(ctx context.Context, a *ent.ConnectedAccount) (google.Ads, error) {
	_, extra, err := google.LoadClient(ctx, h.DB, h.Keys, google.ProviderGoogleAds, google.ProviderGoogleAdsName)
	if err != nil {
		return google.Ads{}, fmt.Errorf("the platform Google Ads client is not configured")
	}
	tok, err := h.Tokens.AccessToken(ctx, a)
	if err != nil {
		return google.Ads{}, fmt.Errorf("google ads token: %w", err)
	}
	ads := google.AdsFromSettings(h.HTTP, extra, tok)
	ads.LoginCustomerID = googleads.LoginCustomer(a)
	return ads, nil
}

// RunAccount runs one account's free fixes now.
func (o *AutoOptimiser) RunAccount(ctx context.Context, a *ent.ConnectedAccount) error {
	ads, err := o.H.googleAds(ctx, a)
	if err != nil {
		return err
	}
	return o.runGoogle(ctx, ads, a)
}

func (o *AutoOptimiser) runGoogle(ctx context.Context, ads google.Ads, a *ent.ConnectedAccount) error {
	db := o.H.DB
	t, err := db.Tenant.Get(ctx, a.TenantID)
	if err != nil {
		return err
	}
	// Starter posts organically only: the automatic improvements start at Lite (adtier, owner
	// 2026-12-01). An unread plan skips this run; the next one tries again.
	if !o.has(ctx, a, adtier.AutoOptimise) {
		return nil
	}
	var errs []error
	if on(ctx, db, a.TenantID, KeyAutoAssets) {
		groups, err := ads.AssetGroups(ctx, a.ExternalID)
		if err != nil {
			errs = append(errs, err)
		}
		p := loadProfile(ctx, t, o.H.facts(t.ID), o.H.Web)
		if len(groups) > 0 {
			p.Videos = o.H.videos(ctx, t.ID)
			videos := 1
			if o.has(ctx, a, adtier.AssetUploads) {
				videos = maxVideos
			}
			for _, g := range groups {
				o.fillGroup(ctx, ads, a, g, p, videos)
			}
		}
		errs = append(errs, o.runAssets(ctx, ads, a, groups, p)...)
	}
	if on(ctx, db, a.TenantID, KeyAutoAutomation) {
		if err := o.automation(ctx, ads, a); err != nil {
			errs = append(errs, err)
		}
	}
	if on(ctx, db, a.TenantID, KeyAutoLeadReady) {
		if err := o.leadReady(ctx, ads, a, t, LeadReadyOptions{}); err != nil {
			errs = append(errs, err)
		}
		// Replacement asset groups the owner approved: one Eligible check each per run.
		if err := o.followReplacements(ctx, ads, a); err != nil {
			errs = append(errs, err)
		}
	}
	if on(ctx, db, a.TenantID, KeyAutoRecommend) {
		if err := o.recommendations(ctx, ads, a); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// settled reports a key the optimiser must not try again: undone, dismissed or approved by the
// owner, or refused by Google in the last week.
func (o *AutoOptimiser) settled(ctx context.Context, a *ent.ConnectedAccount, key string) bool {
	return o.settledExcept(ctx, a, key, ownerRetry(ctx))
}

// settledExcept is settled, with retryFailed letting an owner-approved run try a refused change again.
func (o *AutoOptimiser) settledExcept(ctx context.Context, a *ent.ConnectedAccount, key string, retryFailed bool) bool {
	rows, err := o.H.DB.AuditLog.Query().
		Where(auditlog.TenantIDEQ(a.TenantID), auditlog.EventEQ(EventOptimise), auditlog.SubjectIDEQ(a.ID),
			payloadIs("key", key)).
		Order(ent.Desc(auditlog.FieldOccurredAt)).Limit(5).All(ctx)
	if err != nil {
		return true // unsure: do nothing rather than repeat a change
	}
	for _, r := range rows {
		c := changeOf(r)
		switch c.Status {
		case ChangeUndone, ChangeDismissed, ChangeApproved, ChangeApplied, ChangeManual, ChangeResolved:
			return true
		case ChangeFailed:
			if !retryFailed && o.now().Sub(r.OccurredAt) < 7*24*time.Hour {
				return true
			}
		}
	}
	return false
}

func (o *AutoOptimiser) log(ctx context.Context, a *ent.ConnectedAccount, c Change) {
	c.Platform, c.AccountID = "google", a.ID.String()
	if c.By == "" {
		c.By = "MarketFlow"
	}
	actor, subject := "marketflow-optimiser", "connected_account"
	// A change tried again (it failed, or waits as a manual step) updates its own record: one
	// record per key, the earlier tries kept as its attempts, so a later success supersedes them.
	if c.Key != "" {
		prev, err := o.H.DB.AuditLog.Query().
			Where(auditlog.TenantIDEQ(a.TenantID), auditlog.EventEQ(EventOptimise), auditlog.SubjectIDEQ(a.ID), payloadIs("key", c.Key)).
			Order(ent.Desc(auditlog.FieldOccurredAt)).First(ctx)
		if err == nil {
			if old := changeOf(prev); retried(old.Status) {
				now := o.now().UTC()
				c.LastAt = &now
				c.Attempts = foldAttempt(old.Attempts, Attempt{At: old.when(), Status: old.Status, Error: old.Error})
				if _, err := prev.Update().SetPayload(c.payload()).Save(ctx); err != nil {
					o.Logger.Warn("auto-optimiser: change not logged", zap.String("key", c.Key), zap.Error(err))
				}
				return
			}
		}
	}
	if _, err := o.H.DB.AuditLog.Create().SetTenantID(a.TenantID).SetScope("tenant").SetEvent(EventOptimise).
		SetActor(actor).SetSubjectType(subject).SetSubjectID(a.ID).SetPayload(c.payload()).Save(ctx); err != nil {
		o.Logger.Warn("auto-optimiser: change not logged", zap.String("key", c.Key), zap.Error(err))
	}
}

// fillGroup adds texts and a video to one asset group, one change (and one Undo) per kind, so a
// headline Google refuses never holds back the descriptions.
// videos is how many videos the group should hold (15 on a plan with video uploads, else 1).
func (o *AutoOptimiser) fillGroup(ctx context.Context, ads google.Ads, a *ent.ConnectedAccount, g google.AssetGroup, p Profile, videos int) {
	for _, k := range materialKinds {
		target := autoTargets[k.Field]
		key := KindGroupAssets + ":" + g.ID + ":" + k.Field
		if k.Field == "YOUTUBE_VIDEO" {
			target = videos
			// One change per batch: the key carries the count, so more videos can follow later.
			key += ":" + strconv.Itoa(g.Count[k.Field])
		}
		need := target - g.Count[k.Field]
		if need <= 0 || (k.Limit == 0 && k.Field != "YOUTUBE_VIDEO") || o.settled(ctx, a, key) {
			continue // pictures stay the owner's choice (people in them, rights)
		}
		var add []google.GroupAsset
		var points []string
		if k.Field == "YOUTUBE_VIDEO" {
			for _, id := range p.Videos {
				if !g.Videos[id] && len(add) < need {
					add, points = append(add, google.GroupAsset{FieldType: k.Field, YouTubeID: id}), append(points, "https://youtu.be/"+id)
				}
			}
		} else {
			for _, s := range o.texts(ctx, a.TenantID, k, p, g.Texts, need) {
				add, points = append(add, google.GroupAsset{FieldType: k.Field, Text: s}), append(points, s)
			}
		}
		if len(add) == 0 {
			continue
		}
		name := k.Name + "s"
		if len(add) == 1 {
			name = k.Name
		}
		c := Change{CampaignID: g.CampaignID, CampaignName: g.CampaignName, Kind: KindGroupAssets, Key: key,
			Title: fmt.Sprintf("Added %d %s to the ad group \"%s\"", len(add), name, g.Name), Points: points}
		links, err := ads.AddGroupAssetsLinked(ctx, a.ExternalID, g.ID, add)
		if err != nil {
			c.Status, c.Error = ChangeFailed, safeErr(err)
		} else {
			c.Status, c.Undo = ChangeApplied, map[string]any{"asset_group_assets": links}
			for _, x := range add {
				g.Texts[strings.ToLower(x.Text)] = true
			}
		}
		o.log(ctx, a, c)
	}
}

// texts are up to need new texts of one kind: marketflow-ai's drafts first, then the business's
// own service names and descriptions, within the limit and not already in the group.
func (o *AutoOptimiser) texts(ctx context.Context, tid uuid.UUID, k materialKind, p Profile, have map[string]bool, need int) []string {
	cands := o.suggest(ctx, tid, aiField[k.Field], p)
	cands = append(cands, materialTexts(k, p, have)...)
	var out []string
	seen := map[string]bool{}
	for _, s := range cands {
		s = strings.TrimSpace(strings.Trim(strings.TrimSpace(s), "\"!"))
		low := strings.ToLower(s)
		if s == "" || utf8.RuneCountInString(s) > k.Limit || have[low] || seen[low] {
			continue
		}
		seen[low] = true
		out = append(out, s)
		if len(out) == need {
			break
		}
	}
	return out
}

// suggest asks marketflow-ai's free writer for one field; nil when it is not reachable.
func (o *AutoOptimiser) suggest(ctx context.Context, tid uuid.UUID, field string, p Profile) []string {
	if o.AIURL == "" || field == "" {
		return nil
	}
	offer := strings.Join(p.Services, "; ")
	body, _ := json.Marshal(map[string]any{"tenant_id": tid.String(), "field": field,
		"form": map[string]string{"offer": clip(offer, 500), "ad_name": p.Name, "goal": "leads"}})
	cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(cctx, http.MethodPost, strings.TrimSuffix(o.AIURL, "/")+"/api/v1/internal/os/field-suggest", bytes.NewReader(body))
	if err != nil {
		return nil
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(httpware.HeaderAPIKey, o.AIKey)
	hc := o.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil
	}
	var out struct {
		Items []string `json:"items"`
	}
	if json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&out) != nil {
		return nil
	}
	return out.Items
}

// automation opts running Performance Max campaigns in to Google's own asset automation where a
// type was opted out.
func (o *AutoOptimiser) automation(ctx context.Context, ads google.Ads, a *ent.ConnectedAccount) error {
	camps, err := ads.AutomationSettings(ctx, a.ExternalID)
	if err != nil {
		return err
	}
	for _, c := range camps {
		key := KindAutomation + ":" + c.ID
		next := slices.Clone(c.Settings)
		var flipped []string
		listed := map[string]bool{}
		for i, s := range next {
			listed[s.Type] = true
			if slices.Contains(automationTypes, s.Type) && s.Status == "OPTED_OUT" {
				next[i].Status = "OPTED_IN"
				flipped = append(flipped, words(s.Type))
			}
		}
		for _, t := range automationTypes {
			if !listed[t] && len(c.Settings) > 0 {
				next = append(next, google.AutomationSetting{Type: t, Status: "OPTED_IN"})
				flipped = append(flipped, words(t))
			}
		}
		if len(flipped) == 0 || o.settled(ctx, a, key) {
			continue
		}
		ch := Change{CampaignID: c.ID, CampaignName: c.Name, Kind: KindAutomation, Key: key,
			Title: "Turned on Google's automatic assets in \"" + c.Name + "\"", Points: flipped}
		if err := ads.SetAutomation(ctx, a.ExternalID, c.ID, next); err != nil {
			ch.Status, ch.Error = ChangeFailed, safeErr(err)
		} else {
			ch.Status, ch.Undo = ChangeApplied, map[string]any{"settings": c.Settings}
		}
		o.log(ctx, a, ch)
	}
	return nil
}

// recommendations applies the free asset recommendations and lists the rest for approval. A
// listed recommendation Google no longer proposes is marked expired.
func (o *AutoOptimiser) recommendations(ctx context.Context, ads google.Ads, a *ent.ConnectedAccount) error {
	recs, err := ads.Recommendations(ctx, a.ExternalID)
	if err != nil {
		return err
	}
	open := map[string]bool{}
	for _, r := range recs {
		if skippedRecs[r.Type] {
			continue
		}
		key := KindRecommendation + ":" + r.ResourceName
		open[key] = true
		if freeRecs[r.Type] && r.CampaignID != "" {
			if !o.settled(ctx, a, key) {
				o.applyFree(ctx, ads, a, r, key)
			}
			continue
		}
		if o.settled(ctx, a, key) || o.pending(ctx, a, key) {
			continue
		}
		o.log(ctx, a, Change{CampaignID: r.CampaignID, Kind: KindRecommendation, Key: key, Status: ChangePending,
			Title: "Google suggests: " + strings.ToLower(words(r.Type)), Spend: changesSpend(r.Type),
			Undo: map[string]any{"recommendation": r.ResourceName, "type": r.Type}})
	}
	return o.expire(ctx, a, open)
}

func (o *AutoOptimiser) pending(ctx context.Context, a *ent.ConnectedAccount, key string) bool {
	n, err := o.H.DB.AuditLog.Query().
		Where(auditlog.TenantIDEQ(a.TenantID), auditlog.EventEQ(EventOptimise), auditlog.SubjectIDEQ(a.ID),
			payloadIs("key", key), payloadIs("status", ChangePending)).Count(ctx)
	return err != nil || n > 0
}

// payloadIs matches a change whose payload field equals value.
func payloadIs(field, value string) predicate.AuditLog {
	return func(s *entsql.Selector) {
		s.Where(sqljson.ValueEQ(auditlog.FieldPayload, value, sqljson.Path(field)))
	}
}

// expire marks listed recommendations Google stopped proposing.
func (o *AutoOptimiser) expire(ctx context.Context, a *ent.ConnectedAccount, open map[string]bool) error {
	rows, err := o.H.DB.AuditLog.Query().
		Where(auditlog.TenantIDEQ(a.TenantID), auditlog.EventEQ(EventOptimise), auditlog.SubjectIDEQ(a.ID),
			payloadIs("status", ChangePending)).
		Limit(200).All(ctx)
	if err != nil {
		return err
	}
	for _, r := range rows {
		c := changeOf(r)
		if c.Kind == KindRecommendation && !open[c.Key] {
			c.Status = ChangeExpired
			_, _ = r.Update().SetPayload(c.payload()).Save(ctx)
		}
	}
	return nil
}

// applyFree applies an asset recommendation and keeps the campaign asset links it made for Undo.
func (o *AutoOptimiser) applyFree(ctx context.Context, ads google.Ads, a *ent.ConnectedAccount, r google.Recommendation, key string) {
	ch := Change{CampaignID: r.CampaignID, Kind: KindRecAssets, Key: key, Title: "Applied Google's " + strings.ToLower(words(r.Type)) + " suggestion"}
	before, err := ads.CampaignAssetLinks(ctx, a.ExternalID, r.CampaignID)
	if err != nil {
		return // not applied: without the list before it the change could not be undone
	}
	if err := ads.ApplyRecommendation(ctx, a.ExternalID, r.ResourceName); err != nil {
		ch.Status, ch.Error = ChangeFailed, safeErr(err)
		o.log(ctx, a, ch)
		return
	}
	after, _ := ads.CampaignAssetLinks(ctx, a.ExternalID, r.CampaignID)
	var added []string
	for _, l := range after {
		if !slices.Contains(before, l) {
			added = append(added, l)
		}
	}
	ch.Status, ch.Points = ChangeApplied, []string{fmt.Sprintf("%d new assets on the campaign", len(added))}
	if len(added) > 0 {
		ch.Undo = map[string]any{"campaign_assets": added}
	}
	o.log(ctx, a, ch)
}
