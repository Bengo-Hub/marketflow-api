package adsetup

import (
	"context"
	"errors"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/auditlog"
	"github.com/bengobox/marketflow-api/internal/integrations/meta"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
)

// Fixes MarketFlow makes itself on a running Meta ad set (owner, 2026-12-07; growth plan Phase 2),
// only what Meta allows on an existing ad set (the targeting spec, meta/adsets.go). Neither
// changes the budget, so each is applied on its own with Undo, like Google's free fixes:
//   - automatic placements for an ad set that names its own placements;
//   - Advantage+ audience, when the business keeps it on in Ads setup (the same switch as new
//     boosts), for an ad set whose age floor is 25 or lower (a higher floor is a hard age limit
//     that Advantage+ audience would loosen, so it is left alone).
// Ad sets of a special ad category are never changed. Undo puts back only the keys the fix
// changed, on the ad set's current spec, so a later change by the owner is kept.

// Change kinds of the ad set fixes.
const (
	KindMetaPlacements = "meta_auto_placements"
	KindMetaAudience   = "meta_advantage_audience"
)

// KeyMetaAdSetFixes bounds the ad set updates of one run (platform svcconfig, default 10, 1 to 50).
const KeyMetaAdSetFixes = "ads.auto_optimise.meta_adset_fixes_per_run"

// metaRecOf is Meta's own recommendation type that one of these fixes stands in for.
var metaRecOf = map[string]string{"AUTOMATIC_PLACEMENTS": KindMetaPlacements, "ADVANTAGE_PLUS_AUDIENCE": KindMetaAudience}

func metaFixKey(kind, adSetID string) string { return "meta_fix:" + kind + ":" + adSetID }

// metaAdSets applies the free ad set fixes. It returns the ad sets each fix kind covers, so Meta's
// matching recommendation for them is not listed twice.
func (o *AutoOptimiser) metaAdSets(ctx context.Context, a *ent.ConnectedAccount, tok string) (map[string]map[string]bool, error) {
	covered := map[string]map[string]bool{KindMetaPlacements: {}, KindMetaAudience: {}}
	sets, err := o.H.Meta.ActiveAdSets(ctx, tok, a.ExternalID, 100)
	if err != nil {
		return covered, err
	}
	budget := 10
	if n, err := strconv.Atoi(strings.TrimSpace(svcconfig.Value(ctx, o.H.DB, uuid.Nil, KeyMetaAdSetFixes))); err == nil && n >= 1 && n <= 50 {
		budget = n
	}
	audience := on(ctx, o.H.DB, a.TenantID, KeyMetaAudience)
	ended := map[string]bool{}
	defer func() { o.metaEnded(ctx, a, ended) }()
	for _, s := range sets {
		if s.Special() || s.ID == "" || s.Targeting == nil {
			continue
		}
		if s.Ended(o.now()) {
			ended[metaFixKey(KindMetaPlacements, s.ID)], ended[metaFixKey(KindMetaAudience, s.ID)] = true, true
			continue
		}
		// A fix already made, undone or dismissed on this ad set also covers Meta's suggestion.
		for kind := range covered {
			if o.settled(ctx, a, metaFixKey(kind, s.ID)) {
				covered[kind][s.ID] = true
			}
		}
		if meta.ManualPlacements(s.Targeting) {
			covered[KindMetaPlacements][s.ID] = true
			if budget > 0 && o.metaFix(ctx, a, tok, &s, KindMetaPlacements) {
				budget--
			}
		}
		if audience && !meta.AdvantageAudienceOn(s.Targeting) && meta.AgeMin(s.Targeting) <= 25 {
			covered[KindMetaAudience][s.ID] = true
			if budget > 0 && o.metaFix(ctx, a, tok, &s, KindMetaAudience) {
				budget--
			}
		}
	}
	return covered, nil
}

// metaEnded closes the refused fixes of ad sets that have ended (keys are their fix keys): there is
// nothing left to fix. The first run after 2026-12-28 left ten of them on one account.
func (o *AutoOptimiser) metaEnded(ctx context.Context, a *ent.ConnectedAccount, keys map[string]bool) {
	if len(keys) == 0 {
		return
	}
	rows, err := o.H.DB.AuditLog.Query().
		Where(auditlog.TenantIDEQ(a.TenantID), auditlog.EventEQ(EventOptimise), auditlog.SubjectIDEQ(a.ID), payloadIs("status", ChangeFailed)).
		Limit(200).All(ctx)
	if err != nil {
		return
	}
	for _, r := range rows {
		if c := changeOf(r); keys[c.Key] {
			o.settle(ctx, r, c, ChangeResolved, "The ad set has ended, so there is nothing to change.")
		}
	}
}

// fixTargeting is the spec after the fix and the touched keys' values before it (nil: absent).
func fixTargeting(kind string, t map[string]any) (next, before map[string]any) {
	next = make(map[string]any, len(t))
	for k, v := range t {
		next[k] = v
	}
	before = map[string]any{}
	keep := func(k string) {
		if _, done := before[k]; !done {
			before[k] = t[k] // nil when absent
		}
	}
	switch kind {
	case KindMetaPlacements:
		for _, k := range meta.PlacementKeys {
			if _, ok := t[k]; ok {
				keep(k)
				delete(next, k)
			}
		}
	case KindMetaAudience:
		// Undo turns it off explicitly: since v23 Meta refuses a set age without the flag.
		before["targeting_automation"] = map[string]any{"advantage_audience": 0}
		if cur, ok := t["targeting_automation"].(map[string]any); ok {
			before["targeting_automation"] = cur
		}
		ta := map[string]any{}
		if cur, ok := t["targeting_automation"].(map[string]any); ok {
			for k, v := range cur {
				ta[k] = v
			}
		}
		ta["advantage_audience"] = 1
		next["targeting_automation"] = ta
		// With Advantage+ audience on, age_max is fixed at 65 and a suggestion only.
		if _, ok := t["age_max"]; ok {
			keep("age_max")
			delete(next, "age_max")
		}
	}
	return next, before
}

var metaFixWords = map[string][2]string{
	KindMetaPlacements: {"Automatic placements on \"%s\"",
		"Meta now shows this ad set wherever it expects the best results for the same budget (Facebook, Instagram, Messenger and Audience Network), instead of the placements chosen by hand."},
	KindMetaAudience: {"Advantage+ audience on \"%s\"",
		"Meta now finds people beyond the chosen audience when it expects better results for the same budget; the locations, age floor and exclusions stay as they were."},
}

// metaFix applies one fix to one ad set unless it is already settled, and logs it. It reports
// whether a write was sent to Meta.
func (o *AutoOptimiser) metaFix(ctx context.Context, a *ent.ConnectedAccount, tok string, s *meta.AdSet, kind string) bool {
	key := metaFixKey(kind, s.ID)
	if o.settled(ctx, a, key) || o.pending(ctx, a, key) {
		return false
	}
	next, before := fixTargeting(kind, s.Targeting)
	if _, ok := next["geo_locations"]; !ok {
		return false // Meta needs locations in every spec; one read without them is not sent back
	}
	words := metaFixWords[kind]
	c := Change{Kind: kind, Key: key, CampaignID: s.CampaignID, CampaignName: s.Campaign.Name,
		Title:  strings.Replace(words[0], "%s", clip(firstNonBlank(s.Name, s.ID), 80), 1),
		Points: []string{words[1], "It does not change the budget. Meta may take a few days to learn again after a targeting change."}}
	if err := o.H.Meta.UpdateAdSetTargeting(ctx, tok, s.ID, next); err != nil {
		c.Status, c.Error = ChangeFailed, clip(safeErr(err), 300)
		o.log(ctx, a, c)
		return true
	}
	c.Status = ChangeApplied
	c.Undo = map[string]any{"adset_id": s.ID, "before": before}
	o.log(ctx, a, c)
	s.Targeting = next // a second fix on the same ad set starts from this one
	return true
}

// metaUndoFix puts back the keys a fix changed, on the ad set's current spec.
func (o *AutoOptimiser) metaUndoFix(ctx context.Context, tok string, c Change) error {
	id, _ := c.Undo["adset_id"].(string)
	before, _ := c.Undo["before"].(map[string]any)
	if id == "" || before == nil {
		return errNotNow
	}
	cur, err := o.H.Meta.AdSetTargeting(ctx, tok, id)
	if err != nil {
		return err
	}
	for k, v := range before {
		if v == nil {
			delete(cur, k)
		} else {
			cur[k] = v
		}
	}
	if err := o.H.Meta.UpdateAdSetTargeting(ctx, tok, id, cur); err != nil {
		return errors.Join(errMetaRefused, err)
	}
	return nil
}

// ownRetryOne is the owner's Try again on a Meta or YouTube record: a refused fix is sent once
// more and the lists are read again; a record the pass did not change gets a note.
func (o *AutoOptimiser) ownRetryOne(ctx context.Context, a *ent.ConnectedAccount, row *ent.AuditLog) (Change, error) {
	ctx = WithOwnerRetry(ctx)
	c := changeOf(row)
	if !retried(c.Status) {
		return c, errNotNow
	}
	was := payloadJSON(row)
	err := o.RunAccount(ctx, a)
	fresh, ferr := o.H.DB.AuditLog.Get(ctx, row.ID)
	if ferr != nil {
		return c, err
	}
	now := changeOf(fresh)
	if payloadJSON(fresh) == was && retried(now.Status) {
		o.note(ctx, fresh, now, "Tried again; nothing new to send this time (see the reason above)")
		if f2, e2 := o.H.DB.AuditLog.Get(ctx, row.ID); e2 == nil {
			now = changeOf(f2)
		}
	}
	return now, err
}

// errMetaRefused marks a write Meta did not accept.
var errMetaRefused = errors.New("Meta did not accept it")

// isMetaFix reports one of MarketFlow's own ad set fixes.
func isMetaFix(kind string) bool { return kind == KindMetaPlacements || kind == KindMetaAudience }
