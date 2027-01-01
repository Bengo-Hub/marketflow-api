package adsetup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	sharedcache "github.com/Bengo-Hub/cache"
	authclient "github.com/Bengo-Hub/shared-auth-client"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/auditlog"
	"github.com/bengobox/marketflow-api/internal/ent/connectedaccount"
	"github.com/bengobox/marketflow-api/internal/httpapi"
	"github.com/bengobox/marketflow-api/internal/integrations/google"
	"github.com/bengobox/marketflow-api/internal/modules/googleads"
	"github.com/bengobox/marketflow-api/internal/platform/adtier"
	"github.com/bengobox/marketflow-api/internal/platform/library"
)

// The auto-optimiser's log on the campaign page: what MarketFlow changed on its own (with Undo)
// and what waits for the owner's approval (Approve or Dismiss).

// OptimiseLog handles GET /api/v1/ads-setup/optimise?account_id=&campaign_id=: the newest 50
// changes of the business, of one ad account or one campaign, one record per change (its
// earlier failed tries in attempts), with steps and exact Google Ads links where the owner acts.
// @Summary Auto-optimiser changes and approvals
// @Tags Ads
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param account_id query string false "Connected account id"
// @Param campaign_id query string false "Platform campaign id"
// @Param platform query string false "google, meta, tiktok or youtube"
// @Success 200 {object} map[string]interface{}
// @Security bearerAuth
// @Router /ads-setup/optimise [get]
func (h *Handler) OptimiseLog(w http.ResponseWriter, r *http.Request) {
	tid, ok := tenantOf(w, r)
	if !ok {
		return
	}
	q := h.DB.AuditLog.Query().Where(auditlog.TenantIDEQ(tid), auditlog.EventEQ(EventOptimise))
	if s := r.URL.Query().Get("account_id"); s != "" {
		id, err := uuid.Parse(s)
		if err != nil {
			httpapi.Error(w, http.StatusBadRequest, "invalid_account", "invalid account id", nil)
			return
		}
		q = q.Where(auditlog.SubjectIDEQ(id))
	}
	if c := r.URL.Query().Get("campaign_id"); c != "" {
		if !digitsOnly(c) {
			httpapi.Error(w, http.StatusBadRequest, "invalid_campaign", "invalid campaign id", nil)
			return
		}
		q = q.Where(payloadIs("campaign_id", c))
	}
	// platform=youtube lists the YouTube audit without the channel's id (youtube_audit.go).
	if p := r.URL.Query().Get("platform"); p != "" {
		if p != "google" && p != "meta" && p != "tiktok" && p != "youtube" {
			httpapi.Error(w, http.StatusBadRequest, "invalid_platform", "platform is google, meta, tiktok or youtube", nil)
			return
		}
		q = q.Where(payloadIs("platform", p))
	}
	// Rows are read deeper than the records shown, so retries of one change fold into one record.
	rows, err := q.Order(ent.Desc(auditlog.FieldOccurredAt)).Limit(300).All(r.Context())
	if err != nil {
		h.fail(w, err)
		return
	}
	list := make([]Change, 0, len(rows))
	accounts := map[uuid.UUID]bool{}
	for _, row := range rows {
		if kind, _ := row.Payload["kind"].(string); kind == KindBudget || kind == KindBudgetReached || kind == KindBudgetThrottle {
			continue // on the budget card
		}
		list = append(list, changeOf(row))
		if row.SubjectID != nil {
			accounts[*row.SubjectID] = true
		}
	}
	customers := map[string]string{}
	if len(accounts) > 0 {
		ids := make([]uuid.UUID, 0, len(accounts))
		for id := range accounts {
			ids = append(ids, id)
		}
		if accs, err := h.DB.ConnectedAccount.Query().Where(connectedaccount.IDIn(ids...), connectedaccount.TenantIDEQ(tid)).All(r.Context()); err == nil {
			for _, a := range accs {
				if a.AccountType == typeGoogle {
					customers[a.ID.String()] = a.ExternalID
				}
			}
		}
	}
	out := groupChanges(list)
	if len(out) > 50 {
		out = out[:50]
	}
	for i := range out {
		h.show(&out[i], customers[out[i].AccountID], tid)
		out[i].CanUndo = out[i].CanUndo && out[i].Status == ChangeApplied
	}
	resp := map[string]any{"changes": out, "can_manage": h.canManage(r.Context(), tid)}
	if locked := h.Gate.Locked(r.Context(), tid); len(locked) > 0 {
		resp["locked"] = locked // what the plan does not include, with the plan that adds it
	}
	if s := r.URL.Query().Get("account_id"); s != "" {
		// When the account was last checked: the owner's Check now, else the scheduled run.
		if id, err := uuid.Parse(s); err == nil {
			if acc, err := h.DB.ConnectedAccount.Query().Where(connectedaccount.IDEQ(id), connectedaccount.TenantIDEQ(tid)).Only(r.Context()); err == nil {
				run, _ := acc.Metadata[autoMeta].(map[string]any)
				last, _ := run["last_run"].(string)
				if s, _ := acc.Metadata[metaLastCheck].(string); s > last {
					last = s
				}
				if last != "" {
					resp["last_checked_at"] = last
				}
				// Google's optimisation score, one point a day (the account's and the campaign's).
				s := scoresOf(acc)
				score := map[string]any{"account": s.Account}
				if c := r.URL.Query().Get("campaign_id"); c != "" && len(s.Campaigns[c]) > 0 {
					score["campaign"] = s.Campaigns[c]
				}
				if len(s.Account) > 0 || score["campaign"] != nil {
					resp["score"] = score
				}
				resp["recommendation_mode"] = RecMode(r.Context(), h.DB, tid)
			}
		}
	}
	httpapi.JSON(w, http.StatusOK, resp)
}

func digitsOnly(s string) bool {
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return s != "" && len(s) <= 20
}

// OptimiseUndo, OptimiseApprove and OptimiseDismiss handle POST
// /api/v1/ads-setup/optimise/{id}/undo|approve|dismiss (the approving roles only).
// @Summary Undo, approve or dismiss an auto-optimiser change
// @Tags Ads
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param id path string true "Change id"
// @Success 200 {object} Change
// @Security bearerAuth
// @Router /ads-setup/optimise/{id}/undo [post]
func (h *Handler) OptimiseUndo(w http.ResponseWriter, r *http.Request) { h.act(w, r, "undo") }

// OptimiseApprove applies a recommendation that waits for approval.
func (h *Handler) OptimiseApprove(w http.ResponseWriter, r *http.Request) { h.act(w, r, "approve") }

// OptimiseDismiss dismisses a recommendation that waits for approval.
func (h *Handler) OptimiseDismiss(w http.ResponseWriter, r *http.Request) { h.act(w, r, "dismiss") }

// errNotNow is a change in a state the action does not fit.
var errNotNow = errors.New("this change cannot do that now")

func (h *Handler) act(w http.ResponseWriter, r *http.Request, action string) {
	tid, ok := tenantOf(w, r)
	if !ok {
		return
	}
	if !h.canManage(r.Context(), tid) {
		httpapi.Error(w, http.StatusForbidden, "forbidden", "only the account owner or an admin can change this", nil)
		return
	}
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_id", "invalid change id", nil)
		return
	}
	ctx := context.WithoutCancel(r.Context())
	if row, err := h.DB.AuditLog.Query().Where(auditlog.IDEQ(id), auditlog.TenantIDEQ(tid), auditlog.EventEQ(EventOptimise)).Only(ctx); err == nil {
		if kind, _ := row.Payload["kind"].(string); kind == KindBudget {
			// A campaign budget change on any platform (adcampaigns budget.go).
			if h.Budget == nil || h.BudgetFail == nil {
				httpapi.Error(w, http.StatusConflict, "not_now", errNotNow.Error(), nil)
				return
			}
			rec, err := h.Budget(ctx, tid, id, action, userOf(r))
			if err != nil {
				h.BudgetFail(w, err)
				return
			}
			httpapi.JSON(w, http.StatusOK, rec)
			return
		}
	}
	// Approve can send pictures or a video, and an undo can take several calls: longer than a page may
	// wait. Other changes of the account can be decided meanwhile, so the lock is on this one.
	who := userOf(r)
	c, finished, err := inTimeFor(h, w, r, tid, "marketflow:ads-decide:"+id.String(), "decide on a change",
		func(ctx context.Context) (Change, error) { return h.Decide(ctx, tid, id, action, who) },
		func(ctx context.Context, err error) { h.refusedLate(ctx, tid, id, action, err) })
	if !finished {
		httpapi.JSON(w, http.StatusAccepted, Change{ID: id.String(), Working: true})
		return
	}
	if errors.Is(err, errBusy) {
		httpapi.Error(w, http.StatusConflict, "still_working", err.Error(), nil)
		return
	}
	if errors.Is(err, errChangeNotFound) {
		httpapi.Error(w, http.StatusNotFound, "not_found", "change not found", nil)
		return
	}
	if errors.Is(err, errAccountGone) {
		httpapi.Error(w, http.StatusConflict, "reconnect", "the ad account is no longer connected", nil)
		return
	}
	if errors.Is(err, errAdsClient) {
		httpapi.Error(w, http.StatusConflict, "reconnect", "connect the Google Ads account again in Settings, Integrations", nil)
		return
	}
	var ce *CapError
	if errors.As(err, &ce) {
		httpapi.Error(w, http.StatusConflict, "over_cap", ce.Error(), nil)
		return
	}
	if errors.Is(err, errNotNow) {
		httpapi.Error(w, http.StatusConflict, "not_now", err.Error(), nil)
		return
	}
	var pe *PlanError
	if errors.As(err, &pe) {
		httpapi.Error(w, http.StatusPaymentRequired, "plan_required", pe.Error(), map[string]any{"feature": pe.Lock.Feature, "plan": pe.Lock.Plan})
		return
	}
	var le *library.LimitError
	if errors.As(err, &le) {
		httpapi.Error(w, http.StatusConflict, "limit_reached", le.Error(), le.Details())
		return
	}
	if errors.Is(err, errNotSaved) {
		h.fail(w, err)
		return
	}
	if err != nil {
		h.Logger.Warn("auto-optimiser action", zap.String("action", action), zap.Error(err))
		httpapi.Error(w, http.StatusBadGateway, "platform_refused", "The ad platform did not accept it: "+plainAnswer(safeErr(err)), nil)
		return
	}
	c.Undo = nil
	httpapi.JSON(w, http.StatusOK, c)
}

// refusedLate writes on the change that approve, undo or dismiss did not work, when that came after
// the page was told to wait: the page reads the change again and would otherwise show nothing new.
func (h *Handler) refusedLate(ctx context.Context, tid, id uuid.UUID, action string, cause error) {
	log := h.Logger.With(zap.String("change", id.String()), zap.String("action", action))
	log.Warn("auto-optimiser action, after the page had its answer", zap.Error(cause))
	row, err := h.DB.AuditLog.Query().Where(auditlog.IDEQ(id), auditlog.TenantIDEQ(tid), auditlog.EventEQ(EventOptimise)).Only(ctx)
	if err == nil {
		c := changeOf(row)
		c.Points = append(c.Points, action+" on "+time.Now().UTC().Format("2 Jan 2006 15:04")+" UTC did not work: "+plainAnswer(safeErr(cause)))
		err = row.Update().SetPayload(c.payload()).Exec(ctx)
	}
	if err != nil {
		log.Error("the refusal is not on the change", zap.Error(err))
	}
}

var (
	errChangeNotFound = errors.New("change not found")
	errAccountGone    = errors.New("the ad account is no longer connected")
	errAdsClient      = errors.New("the Google Ads connection cannot be used")
	errNotSaved       = errors.New("the change could not be saved")
)

// Decide runs undo, approve or dismiss on one change of the tenant and saves it, for the campaign
// page and for a WhatsApp reply (who acted is kept on the change). The caller checks the role.
func (h *Handler) Decide(ctx context.Context, tid, id uuid.UUID, action, who string) (Change, error) {
	row, err := h.DB.AuditLog.Query().Where(auditlog.IDEQ(id), auditlog.TenantIDEQ(tid), auditlog.EventEQ(EventOptimise)).Only(ctx)
	if ent.IsNotFound(err) {
		return Change{}, errChangeNotFound
	}
	if err != nil {
		return Change{}, fmt.Errorf("%w: %v", errNotSaved, err)
	}
	if row.SubjectID == nil {
		return Change{}, errAccountGone
	}
	a, err := h.DB.ConnectedAccount.Query().Where(connectedaccount.IDEQ(*row.SubjectID), connectedaccount.TenantIDEQ(tid)).Only(ctx)
	if err != nil {
		return Change{}, errAccountGone
	}
	if a.AccountType == typeMeta || a.AccountType == typeYouTube || a.AccountType == typeTikTok {
		// Meta: apply or dismiss a recommendation, undo an ad set fix (meta_auto.go, meta_adsets.go);
		// YouTube: undo an audit fix or dismiss a step (youtube_audit.go).
		if h.Auto == nil {
			return Change{}, errAdsClient
		}
		act := h.Auto.metaAct
		switch a.AccountType {
		case typeYouTube:
			act = h.Auto.youTubeAct
		case typeTikTok:
			act = h.Auto.tikTokAct // tiktok_steps.go: steps only
		}
		c, err := act(ctx, a, changeOf(row), action)
		if err != nil {
			return c, err
		}
		if who != "" {
			c.By = who
		}
		if _, err := row.Update().SetPayload(c.payload()).Save(ctx); err != nil {
			return c, fmt.Errorf("%w: %v", errNotSaved, err)
		}
		return c, nil
	}
	ads, err := h.googleAds(ctx, a)
	if err != nil {
		return Change{}, errAdsClient
	}
	restore := func(m map[string]string) error {
		clean, bad := googleads.CleanMapping(a.ExternalID, m)
		if bad != "" {
			return errors.New(bad)
		}
		return googleads.PatchMetadata(ctx, h.DB, a.ID, map[string]any{googleads.MetaConversionActions: clean})
	}
	cur := changeOf(row)
	var c Change
	switch {
	case action == "approve" && cur.Kind == KindLeadPage && (cur.Status == ChangeManual || (cur.Status == ChangeFailed && businessProfileRefusal(cur.Error))) && h.Auto != nil:
		// The owner approved a replacement asset group for a Business Profile group (never automatic).
		c, err = h.Auto.ReplaceGroup(ctx, ads, a, cur)
		if err == nil {
			c.Points = append(c.Points, "approve on "+time.Now().UTC().Format("2 Jan 2006 15:04")+" UTC")
		}
	case handles(cur.Kind) && h.Auto != nil:
		// Video uploads and Google-made pictures: MarketFlow does these itself (auto_assets.go).
		c, err = h.Auto.Act(ctx, a, cur, action)
	case cur.Kind == KindLeadFunnel && action == "undo" && h.Auto != nil:
		c, err = h.Auto.undoFunnel(ctx, a, cur) // the page is ours, not Google's (auto_funnel.go)
	case cur.Kind == KindCustomerMatch && h.Auto != nil:
		c, err = h.Auto.CustomerMatchAct(ctx, ads, a, cur, action, who)
	case action == "approve" && cur.Kind == KindRecommendation && cur.Status == ChangePending && h.Auto != nil:
		// A recommendation the owner approved: with its Undo, a budget within the Run ads cap.
		c, err = h.Auto.ApproveRec(ctx, ads, a, cur)
		if err == nil {
			c.Points = append(c.Points, "approve on "+time.Now().UTC().Format("2 Jan 2006 15:04")+" UTC")
		}
	default:
		c, err = ApplyAction(ctx, ads, a.ExternalID, cur, action, restore)
	}
	if err != nil {
		return c, err
	}
	if who != "" {
		c.By = who
	}
	if _, err := row.Update().SetPayload(c.payload()).Save(ctx); err != nil {
		return c, fmt.Errorf("%w: %v", errNotSaved, err)
	}
	return c, nil
}

// userOf names who acted, for the log (the signed-in person's email).
func userOf(r *http.Request) string {
	if c, ok := authclient.ClaimsFromContext(r.Context()); ok && c != nil && !c.IsService {
		return c.Email
	}
	return ""
}

// ApplyAction runs undo, approve or dismiss on Google and returns the change as it now is.
// restoreMapping puts back MarketFlow's own conversion mapping (the undo of KindConversions).
func ApplyAction(ctx context.Context, ads google.Ads, customerID string, c Change, action string, restoreMapping func(map[string]string) error) (Change, error) {
	switch action {
	case "undo":
		if c.Status != ChangeApplied || len(c.Undo) == 0 {
			return c, errNotNow
		}
		var err error
		switch c.Kind {
		case KindGroupAssets:
			err = ads.RemoveGroupAssets(ctx, customerID, strsOf(c.Undo["asset_group_assets"]))
		case KindLogos:
			if links := strsOf(c.Undo["campaign_assets"]); len(links) > 0 {
				err = ads.RemoveCampaignAssets(ctx, customerID, links)
			} else {
				err = ads.RemoveGroupAssets(ctx, customerID, strsOf(c.Undo["asset_group_assets"]))
			}
		case KindRecAssets, KindRecommendation:
			err = undoRecommendation(ctx, ads, customerID, c)
		case KindCustomerMatchSignal:
			err = undoListSignal(ctx, ads, customerID, c)
		case KindAutomation:
			var prev []google.AutomationSetting
			b, _ := json.Marshal(c.Undo["settings"])
			if json.Unmarshal(b, &prev) != nil || len(prev) == 0 {
				return c, errNotNow
			}
			err = ads.SetAutomation(ctx, customerID, c.CampaignID, prev)
		case KindLeadPage:
			if _, ok := c.Undo["new_group"].(string); ok {
				err = undoReplacement(ctx, ads, customerID, c) // remove the new group, enable the old one
				break
			}
			gid, _ := c.Undo["group_id"].(string)
			err = ads.SetGroupFinalURLs(ctx, customerID, gid, strsOf(c.Undo["urls"]))
		case KindLeadForm, KindSitelinks, KindCallouts:
			err = ads.RemoveCampaignAssets(ctx, customerID, strsOf(c.Undo["campaign_assets"]))
		case KindAdVideo:
			err = undoVideo(ctx, ads, customerID, c)
		case KindVideoTest:
			rn, _ := c.Undo["new_group"].(string)
			if rn == "" {
				return c, errNotNow
			}
			err = ads.RemoveAssetGroup(ctx, customerID, rn) // the test group goes; the first group never changed
		case KindExclusions:
			err = ads.RemoveAccountNegatives(ctx, customerID, strsOf(c.Undo["criteria"]))
		case KindSearchThemes, KindAudience:
			err = ads.RemoveSignals(ctx, customerID, strsOf(c.Undo["signals"]))
		case KindThemesPruned:
			err = undoPrune(ctx, ads, customerID, c)
		case KindConversions:
			prev := map[string]string{}
			if m, ok := c.Undo["mapping"].(map[string]any); ok {
				for k, v := range m {
					if s, ok := v.(string); ok {
						prev[k] = s
					}
				}
			}
			if restoreMapping == nil {
				return c, errNotNow
			}
			err = restoreMapping(prev) // the conversion actions stay in Google Ads, unused
		default:
			return c, errNotNow
		}
		if err != nil {
			return c, err
		}
		c.Status = ChangeUndone
	case "approve", "dismiss":
		if c.Status == ChangeManual || (c.Status == ChangeFailed && action == "dismiss") {
			// A step for the owner, or a refusal they read: it can be put away, not approved.
			if action == "approve" {
				return c, errNotNow
			}
			if rn, _ := c.Undo["recommendation"].(string); rn != "" && c.Kind == KindRecommendation {
				// A Google Ads step the owner put away is dismissed on Google too (best effort).
				_ = ads.DismissRecommendation(ctx, customerID, rn)
			}
			c.Status = ChangeDismissed
			break
		}
		if c.Kind == KindLeadForm && c.Status == ChangePending {
			// A note that needs the owner's privacy policy link: it can be dismissed, not approved.
			if action == "approve" {
				return c, errNotNow
			}
			c.Status = ChangeDismissed
			break
		}
		if c.Kind == KindLeadPage && c.Status == ChangePending {
			if action == "dismiss" {
				c.Status = ChangeDismissed
				break
			}
			gid, _ := c.Undo["group_id"].(string)
			if err := ads.SetGroupFinalURLs(ctx, customerID, gid, strsOf(c.Undo["urls_new"])); err != nil {
				if !businessProfileRefusal(err.Error()) {
					return c, err
				}
				// The group sends its clicks to the Business Profile: a step in Google Ads now.
				c.Status, c.Error, c.AssetGroupID = ChangeManual, safeErr(err), gid
				c.Steps = businessProfileSteps(strings.Join(strsOf(c.Undo["urls_new"]), ""), groupName(c.Title))
				break
			}
			c.Status = ChangeApplied // now an applied change, with Undo back to the old page
			break
		}
		rn, _ := c.Undo["recommendation"].(string)
		if c.Kind != KindRecommendation || c.Status != ChangePending || rn == "" {
			return c, errNotNow
		}
		if action == "approve" {
			if err := ads.ApplyRecommendation(ctx, customerID, rn); err != nil {
				return c, err
			}
			c.Status = ChangeApproved
		} else {
			if err := ads.DismissRecommendation(ctx, customerID, rn); err != nil {
				return c, err
			}
			c.Status = ChangeDismissed
		}
	default:
		return c, errNotNow
	}
	c.Points = append(c.Points, action+" on "+time.Now().UTC().Format("2 Jan 2006 15:04")+" UTC")
	return c, nil
}

func strsOf(v any) []string {
	list, _ := v.([]any)
	out := make([]string, 0, len(list))
	for _, x := range list {
		if s, ok := x.(string); ok && s != "" {
			out = append(out, s)
		}
	}
	if s, ok := v.([]string); ok {
		return s
	}
	return out
}

// OptimiseNow handles POST /api/v1/ads-setup/{id}/optimise-now: the free fixes for one Google Ads
// account now (the approving roles; at most once every 10 minutes per account).
// @Summary Run the free fixes on one Google Ads account now
// @Tags Ads
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param id path string true "Connected account id"
// @Success 200 {object} map[string]interface{}
// @Security bearerAuth
// @Router /ads-setup/{id}/optimise-now [post]
func (h *Handler) OptimiseNow(w http.ResponseWriter, r *http.Request) {
	tid, ok := tenantOf(w, r)
	if !ok {
		return
	}
	if !h.canManage(r.Context(), tid) || h.Auto == nil {
		httpapi.Error(w, http.StatusForbidden, "forbidden", "only the account owner or an admin can run this", nil)
		return
	}
	_, a, ok := h.load(w, r)
	if !ok {
		return
	}
	if a.AccountType != typeGoogle && a.AccountType != typeMeta {
		httpapi.Error(w, http.StatusBadRequest, "google_only", "automatic fixes run on Google Ads and Meta ad accounts", nil)
		return
	}
	if !h.Gate.Has(r.Context(), tid, adtier.CheckNow) {
		l := adtier.LockOf(adtier.CheckNow)
		httpapi.Error(w, http.StatusPaymentRequired, "plan_required", "Check now comes with the "+l.Plan+" plan; the daily check still runs",
			map[string]any{"feature": l.Feature, "plan": l.Plan})
		return
	}
	if !sharedcache.ClaimPeriod(r.Context(), "mf:ads-autoopt-now:"+a.ID.String(), time.Minute) {
		httpapi.Error(w, http.StatusTooManyRequests, "too_soon", "checked just now; try again in a minute", nil)
		return
	}
	// The owner's Check now re-reads Google and tries refused changes once more (CheckNow).
	checked := time.Now().UTC().Format(time.RFC3339)
	_, finished, err := inTime(h, w, r, a, "check now", func(ctx context.Context) (struct{}, error) {
		err := h.Auto.CheckNow(ctx, a)
		if err != nil {
			h.Logger.Warn("auto-optimiser now", zap.String("account", a.ID.String()), zap.Error(err))
		}
		return struct{}{}, err
	})
	if !finished {
		httpapi.JSON(w, http.StatusAccepted, map[string]any{"ran": true, "working": true, "checked_at": checked})
		return
	}
	if errors.Is(err, errBusy) {
		httpapi.Error(w, http.StatusConflict, "still_working", err.Error(), nil)
		return
	}
	if err != nil {
		httpapi.JSON(w, http.StatusOK, map[string]any{"ran": true, "checked_at": checked, "error": safeErr(err)})
		return
	}
	httpapi.JSON(w, http.StatusOK, map[string]any{"ran": true, "checked_at": checked})
}

// changeRow loads one optimiser record of the tenant and its connected account.
func (h *Handler) changeRow(w http.ResponseWriter, r *http.Request, tid uuid.UUID) (*ent.AuditLog, *ent.ConnectedAccount, bool) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_id", "invalid change id", nil)
		return nil, nil, false
	}
	row, err := h.DB.AuditLog.Query().Where(auditlog.IDEQ(id), auditlog.TenantIDEQ(tid), auditlog.EventEQ(EventOptimise)).Only(r.Context())
	if ent.IsNotFound(err) || (err == nil && row.SubjectID == nil) {
		httpapi.Error(w, http.StatusNotFound, "not_found", "change not found", nil)
		return nil, nil, false
	}
	if err != nil {
		h.fail(w, err)
		return nil, nil, false
	}
	a, err := h.DB.ConnectedAccount.Query().Where(connectedaccount.IDEQ(*row.SubjectID), connectedaccount.TenantIDEQ(tid)).Only(r.Context())
	if err != nil {
		httpapi.Error(w, http.StatusConflict, "reconnect", "the ad account is no longer connected", nil)
		return nil, nil, false
	}
	return row, a, true
}

// OptimiseRetry handles POST /api/v1/ads-setup/optimise/{id}/retry: Try again on a refused change
// or a manual step, now, without the 7-day wait (the approving roles; once per 30 seconds a record).
// @Summary Try one refused auto-optimiser change again now
// @Tags Ads
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param id path string true "Change id"
// @Success 200 {object} Change
// @Security bearerAuth
// @Router /ads-setup/optimise/{id}/retry [post]
func (h *Handler) OptimiseRetry(w http.ResponseWriter, r *http.Request) {
	tid, ok := tenantOf(w, r)
	if !ok {
		return
	}
	if !h.canManage(r.Context(), tid) || h.Auto == nil {
		httpapi.Error(w, http.StatusForbidden, "forbidden", "only the account owner or an admin can change this", nil)
		return
	}
	row, a, ok := h.changeRow(w, r, tid)
	if !ok {
		return
	}
	if !sharedcache.ClaimPeriod(r.Context(), "mf:ads-autoopt-retry:"+row.ID.String(), 30*time.Second) {
		httpapi.Error(w, http.StatusTooManyRequests, "too_soon", "tried just now; try again in a moment", nil)
		return
	}
	c, finished, err := inTime(h, w, r, a, "try again", func(ctx context.Context) (Change, error) {
		c, err := h.Auto.RetryOne(ctx, a, row)
		if err != nil && !errors.Is(err, errNotNow) {
			h.Logger.Warn("auto-optimiser retry", zap.String("change", row.ID.String()), zap.Error(err))
		}
		return c, err
	})
	code := http.StatusOK
	switch {
	case !finished:
		c, code = changeOf(row), http.StatusAccepted
		c.Working = true
	case errors.Is(err, errBusy):
		httpapi.Error(w, http.StatusConflict, "still_working", err.Error(), nil)
		return
	case errors.Is(err, errNotNow):
		httpapi.Error(w, http.StatusConflict, "not_now", "only a refused change or a step in Google Ads can be tried again", nil)
		return
	case err != nil && c.ID == "":
		// Nothing was tried: the account could not be opened.
		httpapi.Error(w, http.StatusBadGateway, "platform_refused", "Could not try again: "+safeErr(err), nil)
		return
	}
	customer := ""
	if a.AccountType == typeGoogle {
		customer = a.ExternalID
	}
	h.show(&c, customer, tid)
	httpapi.JSON(w, code, c)
}

// OptimiseDelete handles DELETE /api/v1/ads-setup/optimise/{id}: removes a refused, dismissed,
// resolved or manual change for good, every row of that issue on the account (the approving roles).
// A row that can still be undone is kept: undo it first.
// @Summary Delete an auto-optimiser change for good
// @Tags Ads
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param id path string true "Change id"
// @Success 200 {object} map[string]interface{}
// @Security bearerAuth
// @Router /ads-setup/optimise/{id} [delete]
func (h *Handler) OptimiseDelete(w http.ResponseWriter, r *http.Request) {
	tid, ok := tenantOf(w, r)
	if !ok {
		return
	}
	if !h.canManage(r.Context(), tid) {
		httpapi.Error(w, http.StatusForbidden, "forbidden", "only the account owner or an admin can change this", nil)
		return
	}
	row, a, ok := h.changeRow(w, r, tid)
	if !ok {
		return
	}
	n, err := DeleteIssue(r.Context(), h.DB, a, changeOf(row))
	if errors.Is(err, errNotNow) {
		httpapi.Error(w, http.StatusConflict, "undo_first", "this change can still be undone; undo it before deleting it", nil)
		return
	}
	if err != nil {
		h.fail(w, err)
		return
	}
	httpapi.JSON(w, http.StatusOK, map[string]any{"deleted": n})
}

// deletable are the statuses a record may be deleted in.
var deletable = map[string]bool{ChangeFailed: true, ChangeDismissed: true, ChangeManual: true, ChangeResolved: true,
	ChangeExpired: true, ChangeUndone: true}

// DeleteIssue hard-deletes the rows of one issue (issueKey) on the account, never a row that can
// still be undone; the record itself must be in a deletable state.
func DeleteIssue(ctx context.Context, db *ent.Client, a *ent.ConnectedAccount, rec Change) (int, error) {
	if !deletable[rec.Status] || (rec.Status == ChangeApplied && len(rec.Undo) > 0) {
		return 0, errNotNow
	}
	rows, err := db.AuditLog.Query().
		Where(auditlog.TenantIDEQ(a.TenantID), auditlog.EventEQ(EventOptimise), auditlog.SubjectIDEQ(a.ID), payloadIs("kind", rec.Kind)).
		Limit(500).All(ctx)
	if err != nil {
		return 0, err
	}
	want := issueKey(rec)
	var ids []uuid.UUID
	for _, r := range rows {
		c := changeOf(r)
		if issueKey(c) != want || (c.Status == ChangeApplied && len(c.Undo) > 0) || c.Status == ChangePending {
			continue
		}
		ids = append(ids, r.ID)
	}
	if len(ids) == 0 {
		return 0, nil
	}
	return db.AuditLog.Delete().Where(auditlog.IDIn(ids...), auditlog.TenantIDEQ(a.TenantID)).Exec(ctx)
}
