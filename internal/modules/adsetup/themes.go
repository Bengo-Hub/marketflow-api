package adsetup

import (
	"context"
	"fmt"
	"hash/fnv"
	"sort"
	"strconv"
	"strings"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/auditlog"
	"github.com/bengobox/marketflow-api/internal/integrations/google"
	"github.com/bengobox/marketflow-api/internal/platform/searchthemes"
)

// Search themes per offering, in the words buyers search (owner, 2026-12-01: "use the kb info and
// s2s info to rewrite catchy and popular search themes ... not just using plain service names").
// The first optimiser echoed the offering names, the site's page titles and "near me", which gave
// Codevertex "books near me" for an invoicing product, "truload kenya" for a brand nobody searches
// and "student login". Now each offering gets the field writer's themes from its description and
// the knowledge base, ranked and widened by Keyword Planner's real monthly searches in the country,
// with the service config vocabulary on top; and the themes the optimiser itself added that its
// rules would no longer write are taken out, with Undo.

// KindThemesPruned is the change that took out search themes the optimiser had added.
const KindThemesPruned = "google_search_themes_pruned"

// themeInput is what the themes are written from (searchthemes.Build): the vocabulary, the field
// writer's themes per offering and Keyword Planner's ideas around them, the same builder Run ads
// uses for a new campaign.
func (o *AutoOptimiser) themeInput(ctx context.Context, ads google.Ads, a *ent.ConnectedAccount, p Profile) searchthemes.Input {
	b := searchthemes.Business{Name: p.Name, City: p.City, Country: p.Country}
	for _, po := range p.Offers {
		b.Offers = append(b.Offers, searchthemes.Offer{Name: po.Name, Description: po.Description, URL: po.URL})
	}
	write := func(ctx context.Context, off searchthemes.Offer, avoid []string) []string {
		return o.suggestForm(ctx, a.TenantID, "search_theme", map[string]string{"offer": clip(off.Name, 120),
			"description": clip(off.Description, 500), "ad_name": p.Name, "goal": "leads",
			"search_terms": clip(strings.Join(off.Terms, "; "), 400), "avoid_words": clip(strings.Join(avoid, "; "), 200)})
	}
	ideas := func(ctx context.Context, seeds []string, page string) ([]google.KeywordIdea, error) {
		return ads.KeywordIdeas(ctx, a.ExternalID, p.Country, seeds, page)
	}
	return searchthemes.Build(ctx, o.H.DB, a.TenantID, b, write, ideas)
}

// searchThemes takes out the themes the optimiser added that its rules no longer write, then fills
// each running asset group towards 50, one change per group and batch.
func (o *AutoOptimiser) searchThemes(ctx context.Context, ads google.Ads, a *ent.ConnectedAccount, groups []google.AssetGroup, p Profile) error {
	signals, err := ads.Signals(ctx, a.ExternalID, "")
	if err != nil {
		return err
	}
	ours := o.themesAdded(ctx, a)
	have := map[string]map[string]bool{}
	unwanted := map[string][]google.Signal{}
	var in *searchthemes.Input
	input := func() searchthemes.Input {
		if in == nil {
			v := o.themeInput(ctx, ads, a, p)
			in = &v
		}
		return *in
	}
	for _, s := range signals {
		if s.Theme == "" {
			continue
		}
		if have[s.GroupID] == nil {
			have[s.GroupID] = map[string]bool{}
		}
		have[s.GroupID][searchthemes.Normal(s.Theme)] = true
		if ours[s.ResourceName] && searchthemes.Unwanted(s.Theme, input()) {
			unwanted[s.GroupID] = append(unwanted[s.GroupID], s)
		}
	}
	for _, g := range groups {
		if bad := unwanted[g.ID]; len(bad) > 0 {
			o.pruneThemes(ctx, ads, a, g, bad, have[g.ID])
		}
		held := have[g.ID]
		need := google.MaxSearchThemes - len(held)
		key := KindSearchThemes + ":" + g.ID + ":" + strconv.Itoa(len(held))
		if need <= 0 || o.settled(ctx, a, key) {
			continue
		}
		add := searchthemes.Pick(searchthemes.Candidates(input()), held, need)
		if len(add) == 0 {
			continue
		}
		c := Change{CampaignID: g.CampaignID, CampaignName: g.CampaignName, AssetGroupID: g.ID, Kind: KindSearchThemes, Key: key,
			Title:  fmt.Sprintf("Added %d search themes to the ad group \"%s\" (%d of %d)", len(add), g.Name, len(held)+len(add), google.MaxSearchThemes),
			Points: add}
		made, refused, err := ads.AddSearchThemes(ctx, a.ExternalID, g.ID, add)
		switch {
		case err != nil:
			c.Status, c.Error = ChangeFailed, safeErr(err)
		default:
			c.Status, c.Undo = ChangeApplied, map[string]any{"signals": made}
			if len(refused) > 0 {
				c.Title = fmt.Sprintf("Added %d search themes to the ad group \"%s\"; Google refused %d", len(made), g.Name, len(refused))
				for t, why := range refused {
					c.Points = append(c.Points, "refused: "+t+" ("+clip(why, 120)+")")
				}
			}
		}
		o.log(ctx, a, c)
	}
	return nil
}

// pruneThemes removes one group's unwanted themes (only ones the optimiser added) as one change
// whose Undo adds them back. held loses the removed themes, so the same run can refill the group.
func (o *AutoOptimiser) pruneThemes(ctx context.Context, ads google.Ads, a *ent.ConnectedAccount, g google.AssetGroup, bad []google.Signal, held map[string]bool) {
	themes := make([]string, 0, len(bad))
	names := make([]string, 0, len(bad))
	for _, s := range bad {
		themes = append(themes, searchthemes.Normal(s.Theme))
		names = append(names, s.ResourceName)
	}
	sort.Strings(themes)
	h := fnv.New64a()
	h.Write([]byte(strings.Join(themes, "|")))
	key := KindThemesPruned + ":" + g.ID + ":" + strconv.FormatUint(h.Sum64(), 36)
	if o.settled(ctx, a, key) {
		return
	}
	c := Change{CampaignID: g.CampaignID, CampaignName: g.CampaignName, AssetGroupID: g.ID, Kind: KindThemesPruned, Key: key,
		Title:  fmt.Sprintf("Took out %d search themes from the ad group \"%s\" that do not match what buyers search", len(themes), g.Name),
		Points: themes}
	if err := ads.RemoveSignals(ctx, a.ExternalID, names); err != nil {
		c.Status, c.Error = ChangeFailed, safeErr(err)
	} else {
		c.Status, c.Undo = ChangeApplied, map[string]any{"themes": themes, "group_id": g.ID}
		for _, t := range themes {
			delete(held, t)
		}
	}
	o.log(ctx, a, c)
}

// themesAdded are the signals the optimiser's applied theme changes made on this account (an
// undone change's signals are gone already). Themes the owner or Google added are never in it.
func (o *AutoOptimiser) themesAdded(ctx context.Context, a *ent.ConnectedAccount) map[string]bool {
	rows, err := o.H.DB.AuditLog.Query().
		Where(auditlog.TenantIDEQ(a.TenantID), auditlog.EventEQ(EventOptimise), auditlog.SubjectIDEQ(a.ID), payloadIs("kind", KindSearchThemes)).
		Order(ent.Desc(auditlog.FieldOccurredAt)).Limit(200).All(ctx)
	out := map[string]bool{}
	if err != nil {
		return out
	}
	for _, r := range rows {
		c := changeOf(r)
		if c.Status != ChangeApplied {
			continue
		}
		for _, s := range strsOf(c.Undo["signals"]) {
			out[s] = true
		}
	}
	return out
}

// undoPrune adds the pruned themes back to their group.
func undoPrune(ctx context.Context, ads google.Ads, customerID string, c Change) error {
	gid, _ := c.Undo["group_id"].(string)
	themes := strsOf(c.Undo["themes"])
	if gid == "" || len(themes) == 0 {
		return errNotNow
	}
	_, _, err := ads.AddSearchThemes(ctx, customerID, gid, themes)
	return err
}
