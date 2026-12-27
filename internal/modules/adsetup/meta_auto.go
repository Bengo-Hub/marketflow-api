package adsetup

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/auditlog"
	"github.com/bengobox/marketflow-api/internal/integrations/meta"
	"github.com/bengobox/marketflow-api/internal/modules/googleads"
	"github.com/bengobox/marketflow-api/internal/platform/adtier"
)

// Meta automatic improvements (owner, 2026-12-07; growth plan Phase 2): the campaign page shows Meta
// the way it shows Google, from the same change log, score series and panel. What Meta's
// Marketing API allows (read 2026-12-07, v27.0 examples) decides each item:
//   - Meta's own recommendations (GET /act_{id}/recommendations). A type Meta lets the API apply
//     waits for the owner's Approve, since Meta has no undo of an apply; one that raises a budget
//     or adds ad sets is marked as changing spend. Any other type is a manual step with Meta's own
//     Ads Manager link.
//   - The opportunity score (0 to 100), read through the business portfolio, which is the only
//     request that returns it; an unknown portfolio shows the recommendations without a score.
//   - Ad rankings below average (insights quality, engagement and conversion ranking): Meta has no
//     write for them and an ad's creative cannot change after it is made, so each is a manual step
//     with the ad's link and what to change.
// Gated like Google: adtier.AutoOptimise for the list and the score.

// Change kinds for Meta.
const (
	KindMetaRecommendation = "meta_recommendation"
	KindMetaRanking        = "meta_ad_ranking"
)

// metaRankWords names a below-average ranking and what usually lifts it (Meta's help on ad
// relevance diagnostics).
var metaRankWords = map[string][2]string{
	"quality":    {"quality", "Use a clearer picture or video and plain words; avoid withheld details, sensational wording and engagement bait."},
	"engagement": {"engagement", "Open with the offer or a question your customers care about in the first second, and show the product in use."},
	"conversion": {"conversion", "Make the next step match the ad: the same offer and price on the form or page, with fewer fields to fill."},
}

var errNoMetaClient = errors.New("the Meta client is not configured")

// runMeta reads a Meta ad account's recommendations, rankings and score, and logs them as changes.
func (o *AutoOptimiser) runMeta(ctx context.Context, a *ent.ConnectedAccount) error {
	if !o.has(ctx, a, adtier.AutoOptimise) {
		return nil
	}
	if o.H.Meta == nil {
		return errNoMetaClient
	}
	tok, err := o.H.token(ctx, a)
	if err != nil || tok == "" {
		return fmt.Errorf("the Meta ad account needs to be connected again")
	}
	var errs []error
	// MarketFlow's own ad set fixes first (meta_adsets.go); Meta's matching recommendation for the
	// same ad set is then not listed twice.
	covered, err := o.metaAdSets(ctx, a, tok)
	if err != nil {
		errs = append(errs, err)
	}
	recs, err := o.H.Meta.Recommendations(ctx, tok, a.ExternalID)
	if err != nil {
		errs = append(errs, err)
	} else {
		open := map[string]bool{}
		for _, r := range recs {
			if key := o.metaRecommendation(ctx, a, r, covered); key != "" {
				open[key] = true
			}
		}
		o.metaClear(ctx, a, KindMetaRecommendation, open, "Meta no longer suggests this.")
	}
	rankings, err := o.H.Meta.AdRankings(ctx, tok, a.ExternalID)
	if err != nil {
		errs = append(errs, err)
	} else {
		open := map[string]bool{}
		for _, r := range rankings {
			if key := o.metaRanking(ctx, a, r); key != "" {
				open[key] = true
			}
		}
		o.metaClear(ctx, a, KindMetaRanking, open, "The ad no longer ranks below average, or it stopped running.")
	}
	o.recordMetaScore(ctx, a, tok)
	return errors.Join(errs...)
}

// metaClear settles the open items of a kind that Meta no longer reports: a manual step becomes
// resolved and an Apply that waits becomes expired (its signature is no longer valid).
func (o *AutoOptimiser) metaClear(ctx context.Context, a *ent.ConnectedAccount, kind string, open map[string]bool, why string) {
	rows, err := o.H.DB.AuditLog.Query().
		Where(auditlog.TenantIDEQ(a.TenantID), auditlog.EventEQ(EventOptimise), auditlog.SubjectIDEQ(a.ID), payloadIs("kind", kind)).
		Limit(500).All(ctx)
	if err != nil {
		return
	}
	for _, r := range rows {
		c := changeOf(r)
		if open[c.Key] {
			continue
		}
		switch c.Status {
		case ChangeManual:
			o.settle(ctx, r, c, ChangeResolved, why)
		case ChangePending:
			o.settle(ctx, r, c, ChangeExpired, why)
		}
	}
}

// metaRecommendation logs one of Meta's recommendations unless the owner already decided on it, it
// already waits, or one of MarketFlow's own ad set fixes covers all its ad sets. It returns the
// item's key ("" when MarketFlow's fix stands in for it).
func (o *AutoOptimiser) metaRecommendation(ctx context.Context, a *ent.ConnectedAccount, r meta.Recommendation, covered map[string]map[string]bool) string {
	kind := r.Kind()
	if kind == "" {
		return ""
	}
	if fix, ok := metaRecOf[kind]; ok && len(r.ObjectIDs) > 0 {
		all := true
		for _, id := range r.ObjectIDs {
			all = all && covered[fix][id]
		}
		if all {
			return ""
		}
	}
	objects := append([]string(nil), r.ObjectIDs...)
	sort.Strings(objects)
	key := "meta_rec:" + kind + ":" + strings.Join(objects, ",")
	if o.settled(ctx, a, key) || o.pending(ctx, a, key) {
		return key
	}
	title := humanRec(kind)
	points := []string{}
	if b := strings.TrimSpace(r.Content.Body); b != "" {
		points = append(points, clip(b, 400))
	}
	if l := strings.TrimSpace(r.Content.LiftEstimate); l != "" {
		points = append(points, "Meta's estimate: "+clip(l, 200))
	}
	c := Change{Kind: KindMetaRecommendation, Key: key, Title: title, Points: points, RecType: kind,
		Spend: meta.SpendingRecommendation(kind), CampaignID: firstID(r.ObjectIDs)}
	if r.URL != "" {
		c.Links = []Link{{Label: "Open in Ads Manager", URL: r.URL}}
	}
	if meta.ApplyableRecommendation(kind) {
		c.Status, c.ApproveLabel = ChangePending, "Apply on Meta"
		c.Points = append(c.Points, "Meta cannot undo this once it is applied, so it waits for your approval.")
		c.Undo = map[string]any{"signature": r.Signature}
	} else {
		c.Status = ChangeManual
		c.Steps = []string{"Open the link below; Ads Manager shows this recommendation on the right ad account.",
			"Read what Meta suggests and press Apply there if you agree.",
			"Come back and press Check now; the item clears once Meta no longer suggests it."}
	}
	o.log(ctx, a, c)
	return key
}

// metaRanking logs a below-average ranking of one ad as a manual step and returns its key ("" when
// the ad ranks average or better).
func (o *AutoOptimiser) metaRanking(ctx context.Context, a *ent.ConnectedAccount, r meta.AdRanking) string {
	low := []string{}
	if meta.BelowAverage(r.Quality) {
		low = append(low, "quality")
	}
	if meta.BelowAverage(r.Engagement) {
		low = append(low, "engagement")
	}
	if meta.BelowAverage(r.Conversion) {
		low = append(low, "conversion")
	}
	if len(low) == 0 || r.AdID == "" {
		return ""
	}
	key := "meta_rank:" + r.AdID + ":" + strings.Join(low, ",")
	if o.settled(ctx, a, key) || o.pending(ctx, a, key) {
		return key
	}
	name := clip(firstNonBlank(r.AdName, r.AdID), 80)
	c := Change{Kind: KindMetaRanking, Key: key, Status: ChangeManual, CampaignID: r.CampaignID, CampaignName: r.CampaignName,
		Title: "\"" + name + "\" ranks below average for " + strings.Join(low, " and ")}
	for _, k := range low {
		c.Points = append(c.Points, "Below average for "+metaRankWords[k][0]+" against ads for the same people in the last 7 days.")
	}
	c.Steps = []string{"Meta cannot change a running ad's creative, so make a new version of this ad (MarketFlow's Studio can remake it)."}
	for _, k := range low {
		c.Steps = append(c.Steps, metaRankWords[k][1])
	}
	c.Steps = append(c.Steps, "Run the new version next to this one for a few days, then pause the weaker one.")
	c.Links = []Link{{Label: "Open the ad in Ads Manager",
		URL: "https://adsmanager.facebook.com/adsmanager/manage/ads?act=" + strings.TrimPrefix(a.ExternalID, "act_") + "&selected_ad_ids=" + r.AdID}}
	o.log(ctx, a, c)
	return key
}

// recordMetaScore keeps today's opportunity score (0 to 100 on Meta, kept as 0 to 1 like Google's).
// An unknown portfolio or a failed read keeps the series as it was.
func (o *AutoOptimiser) recordMetaScore(ctx context.Context, a *ent.ConnectedAccount, tok string) {
	biz, err := o.H.Meta.AdAccountBusiness(ctx, tok, a.ExternalID)
	if err != nil || biz == "" {
		return
	}
	score, ok, err := o.H.Meta.OpportunityScore(ctx, tok, biz, a.ExternalID)
	if err != nil || !ok {
		if err != nil {
			o.Logger.Debug("meta optimiser: opportunity score not read", zap.String("error", safeErr(err)))
		}
		return
	}
	fresh, err := o.H.DB.ConnectedAccount.Get(ctx, a.ID)
	if err != nil {
		return
	}
	s := scoresOf(fresh)
	s.Account = addPoint(s.Account, o.now().UTC().Format(time.DateOnly), score/100)
	if err := googleads.PatchMetadata(ctx, o.H.DB, a.ID, map[string]any{metaScore: s}); err != nil {
		o.Logger.Debug("meta optimiser: opportunity score not kept", zap.Error(err))
	}
}

// metaAct applies or dismisses a Meta recommendation the owner decided on, or undoes one of
// MarketFlow's own ad set fixes.
func (o *AutoOptimiser) metaAct(ctx context.Context, a *ent.ConnectedAccount, c Change, action string) (Change, error) {
	switch {
	case action == "dismiss":
		if c.Status != ChangePending && c.Status != ChangeManual && c.Status != ChangeFailed {
			return c, errNotNow
		}
		c.Status = ChangeDismissed
		return c, nil
	case action == "undo" && isMetaFix(c.Kind):
		if c.Status != ChangeApplied || len(c.Undo) == 0 {
			return c, errNotNow
		}
		tok, err := o.H.token(ctx, a)
		if err != nil || tok == "" {
			return c, errors.New("the Meta ad account needs to be connected again")
		}
		if err := o.metaUndoFix(ctx, tok, c); err != nil {
			return c, err
		}
		c.Status, c.CanUndo = ChangeUndone, false
		c.Points = append(c.Points, "undone on "+o.now().UTC().Format("2 Jan 2006 15:04")+" UTC")
		return c, nil
	case action == "approve" && c.Kind == KindMetaRecommendation && c.Status == ChangePending:
		sig, _ := c.Undo["signature"].(string)
		tok, err := o.H.token(ctx, a)
		if err != nil || tok == "" {
			return c, errors.New("the Meta ad account needs to be connected again")
		}
		if err := o.H.Meta.ApplyRecommendation(ctx, tok, a.ExternalID, sig); err != nil {
			c.Status, c.Error = ChangeFailed, clip(safeErr(err), 300)
			return c, nil
		}
		// Meta has no undo of an apply, so the signature goes and the change shows no Undo.
		c.Status, c.Error, c.Undo, c.CanUndo = ChangeApplied, "", nil, false
		c.Points = append(c.Points, "applied on "+o.now().UTC().Format("2 Jan 2006 15:04")+" UTC")
		return c, nil
	}
	return c, errors.New("nothing to do with this change")
}

// humanRec turns a Meta type such as AUTOMATIC_PLACEMENTS into "Automatic placements".
func humanRec(kind string) string {
	w := strings.ToLower(strings.ReplaceAll(kind, "_", " "))
	if w == "" {
		return "Meta recommendation"
	}
	return strings.ToUpper(w[:1]) + w[1:]
}

func firstID(ids []string) string {
	if len(ids) == 0 {
		return ""
	}
	return ids[0]
}

func firstNonBlank(v ...string) string {
	for _, s := range v {
		if s = strings.TrimSpace(s); s != "" {
			return s
		}
	}
	return ""
}
