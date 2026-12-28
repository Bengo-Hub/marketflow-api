package adsetup

import (
	"context"
	"fmt"
	"strings"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/auditlog"
	"github.com/bengobox/marketflow-api/internal/integrations/google"
	"github.com/bengobox/marketflow-api/internal/modules/creative"
	"github.com/bengobox/marketflow-api/internal/platform/postcaption"
)

// A replacement asset group (owner, 2026-11-30): when an asset group sends its clicks to the linked
// Business Profile (the manual step of auto_view.go), the owner can approve "Create a new asset
// group with your lead page". Never automatic. On Approve MarketFlow makes a new asset group in the
// same campaign whose Final URL is the business's ad destination, with every asset and signal of
// the old group, in one all-or-nothing call and with no Business Profile. Each later optimiser run
// checks the new group once; when Google shows it Eligible the old group is paused. After
// maxReplaceChecks runs without that, MarketFlow stops and says so. All of it is on the same
// record, with Undo (remove the new group, enable the old one again). When Google refuses the new
// group, the record stays a manual step with Google's words added.

// maxReplaceChecks bounds the Eligible checks (one per optimiser run, daily by default).
const maxReplaceChecks = 7

// replaceLabel is the Approve button of a Business Profile lead page step.
const replaceLabel = "Create a new asset group with my lead page"

// replaceRefused starts the reason shown when Google refuses the new asset group.
const replaceRefused = "Google did not accept the new asset group: "

// destination is where a link under an ad or a video goes: the tenant's ads.destination (booking:
// its booking page; website: its website), else the lead page the change named, else the lead page
// about the same thing (leadPageOf), else the booking page. source and medium are the UTM tags of
// where the link is shown.
func (o *AutoOptimiser) destination(ctx context.Context, t *ent.Tenant, pageFor func(about string) string, about, named, source, medium string) string {
	booking := ""
	if o.Portal != "" && t.Slug != "" {
		if on, set := t.Metadata["booking_enabled"].(bool); !set || on {
			booking = postcaption.Tag(o.Portal+"/book/"+t.Slug, "leadpage", source, medium)
		}
	}
	switch creative.Destination(ctx, o.H.DB, t) {
	case creative.DestBooking:
		if booking != "" {
			return booking
		}
	case creative.DestWebsite:
		for _, k := range []string{"website", "website_url"} {
			if s, _ := t.Metadata[k].(string); httpsURL(strings.TrimSpace(s)) {
				return postcaption.Tag(strings.TrimSpace(s), "leadpage", source, medium)
			}
		}
	}
	if httpsURL(named) {
		return named
	}
	if p := pageFor(about); httpsURL(p) {
		return p
	}
	return booking
}

// ReplaceGroup is the Approve of a Business Profile lead page step: it makes the new asset group
// and returns the record as it now is. A Google refusal keeps the manual step (with the reason
// and the try in its attempts); it is not an error of the action.
func (o *AutoOptimiser) ReplaceGroup(ctx context.Context, ads google.Ads, a *ent.ConnectedAccount, c Change) (Change, error) {
	if c.Kind == KindLeadPage && c.Status == ChangeFailed && businessProfileRefusal(c.Error) {
		c.Status = ChangeManual // a refusal logged before the manual status existed
	}
	gid, camp := groupOf(c), c.CampaignID
	if c.Kind != KindLeadPage || c.Status != ChangeManual || gid == "" || !digitsOnly(camp) {
		return c, errNotNow
	}
	t, err := o.H.DB.Tenant.Get(ctx, a.TenantID)
	if err != nil {
		return c, err
	}
	named := newPage(c)
	if !o.ownerPage(ctx, t) {
		named = firstNonEmptyS(o.campaignPage(ctx, t, camp), named) // the campaign's own page may be newer than the step
	}
	dest := o.destination(ctx, t, o.leadPageOf(ctx, t), subject(nil, c.CampaignName, groupName(c.Title)), named, "google", "paid")
	if !httpsURL(dest) {
		return c, fmt.Errorf("there is no lead page or booking page to send the clicks to yet")
	}
	old := groupName(c.Title)
	refused := func(err error) (Change, error) {
		c.Attempts = foldAttempt(c.Attempts, Attempt{At: o.now().UTC(), Status: ChangeFailed, Error: safeErr(err)})
		c.Error = replaceRefused + safeErr(err) + ". The steps below still work."
		return c, nil
	}
	cp, err := ads.ReadGroupCopy(ctx, a.ExternalID, gid)
	if err != nil {
		return refused(err)
	}
	name := clip(old+" (lead page)", 120)
	rn, err := ads.CreateGroupCopy(ctx, a.ExternalID, camp, name, dest, cp)
	if err != nil {
		return refused(err)
	}
	c.Status, c.Error, c.Steps = ChangeApplied, "", nil
	c.Title = "New asset group \"" + name + "\" opens your lead page"
	c.Points = []string{"Opens: " + dest, fmt.Sprintf("Copied %d assets and %d signals from \"%s\"", len(cp.Links), len(cp.SearchThemes)+len(cp.Audiences), old),
		"\"" + old + "\" is paused once Google shows the new group as Eligible"}
	c.Undo = map[string]any{"new_group": rn, "old_group": gid, "urls_new": []string{dest}, "checks": 0}
	return c, nil
}

// followReplacements checks each new asset group once per run and pauses its old group once Google
// shows the new one Eligible; after maxReplaceChecks runs it stops and says so.
func (o *AutoOptimiser) followReplacements(ctx context.Context, ads google.Ads, a *ent.ConnectedAccount) error {
	rows, err := o.H.DB.AuditLog.Query().
		Where(auditlog.TenantIDEQ(a.TenantID), auditlog.EventEQ(EventOptimise), auditlog.SubjectIDEQ(a.ID),
			payloadIs("kind", KindLeadPage), payloadIs("status", ChangeApplied)).Limit(20).All(ctx)
	if err != nil {
		return err
	}
	for _, r := range rows {
		c := changeOf(r)
		newRN, _ := c.Undo["new_group"].(string)
		oldID, _ := c.Undo["old_group"].(string)
		if newRN == "" || oldID == "" || c.Undo["old_paused"] == true || c.Undo["gave_up"] == true {
			continue
		}
		checks, _ := c.Undo["checks"].(float64)
		c.Undo["checks"] = checks + 1
		st, err := ads.AssetGroupPrimaryStatus(ctx, a.ExternalID, google.GroupIDOf(newRN))
		switch {
		case err == nil && st == "ELIGIBLE":
			if perr := ads.SetAssetGroupStatus(ctx, a.ExternalID, oldID, "PAUSED"); perr != nil {
				c.Points = append(c.Points, "Could not pause the old asset group yet: "+safeErr(perr))
			} else {
				c.Undo["old_paused"] = true
				c.Points = append(c.Points, "The new group is Eligible; paused the old asset group on "+o.now().UTC().Format("2 Jan 2006"))
			}
		case int(checks)+1 >= maxReplaceChecks:
			c.Undo["gave_up"] = true
			c.Points = append(c.Points, fmt.Sprintf("The new group was not Eligible after %d checks (Google says %s). Pause the old asset group yourself once it is.",
				maxReplaceChecks, firstNonEmptyS(strings.ToLower(words(st)), "nothing")))
		}
		if _, err := r.Update().SetPayload(c.payload()).Save(ctx); err != nil {
			o.Logger.Warn("auto-optimiser: replacement state not kept")
		}
	}
	return nil
}

// undoReplacement removes the new asset group and enables the old one again when it was paused.
func undoReplacement(ctx context.Context, ads google.Ads, customerID string, c Change) error {
	newRN, _ := c.Undo["new_group"].(string)
	oldID, _ := c.Undo["old_group"].(string)
	if c.Undo["old_paused"] == true && oldID != "" {
		if err := ads.SetAssetGroupStatus(ctx, customerID, oldID, "ENABLED"); err != nil {
			return err
		}
	}
	return ads.RemoveAssetGroup(ctx, customerID, newRN)
}
