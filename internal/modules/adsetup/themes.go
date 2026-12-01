package adsetup

import (
	"context"
	"fmt"
	"hash/fnv"
	"net/url"
	"sort"
	"strconv"
	"strings"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/auditlog"
	"github.com/bengobox/marketflow-api/internal/integrations/google"
	"github.com/bengobox/marketflow-api/internal/platform/searchthemes"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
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

// KeyThemeVocab is the search theme vocabulary: a JSON object with one entry per offering, keyed by
// the offering page's host ("truload.codevertexafrica.com") or the offering's name in lower case,
// and "*" for the whole tenant. Each entry may hold terms (phrases to use first), avoid (words its
// themes never carry), near_me (true or false) and, under "*", min_monthly (the fewest monthly
// searches a Keyword Planner idea needs, default 10). Platform row, tenant fields over it.
const KeyThemeVocab = "ads.search_themes.vocab"

// defaultMinMonthly is the documented fallback for "*".min_monthly.
const defaultMinMonthly = 10

// vocabEntry is one entry of KeyThemeVocab.
type vocabEntry struct {
	Terms, Avoid []string
	NearMe       *bool
	MinMonthly   int64
}

func readVocab(m map[string]any) map[string]vocabEntry {
	out := map[string]vocabEntry{}
	for k, v := range m {
		e, ok := v.(map[string]any)
		if !ok {
			continue
		}
		ve := vocabEntry{Terms: strsOf(e["terms"]), Avoid: strsOf(e["avoid"])}
		if b, ok := e["near_me"].(bool); ok {
			ve.NearMe = &b
		}
		if n, ok := e["min_monthly"].(float64); ok && n >= 0 {
			ve.MinMonthly = int64(n)
		}
		out[strings.ToLower(strings.TrimSpace(k))] = ve
	}
	return out
}

// vocabFor is the entry of an offering: by its page's host first, then by its name.
func vocabFor(v map[string]vocabEntry, o ProfileOffer) (vocabEntry, bool) {
	if u, err := url.Parse(strings.TrimSpace(o.URL)); err == nil && u.Host != "" {
		if e, ok := v[strings.ToLower(u.Hostname())]; ok {
			return e, true
		}
	}
	e, ok := v[strings.ToLower(strings.TrimSpace(o.Name))]
	return e, ok
}

// themeInput is what the themes are written from: the vocabulary, the field writer's themes per
// offering and Keyword Planner's ideas around them. Keyword Planner failing (an account without
// Basic API access, a quota) leaves the ideas out; the themes still come from the vocabulary and
// the field writer.
func (o *AutoOptimiser) themeInput(ctx context.Context, ads google.Ads, a *ent.ConnectedAccount, p Profile) searchthemes.Input {
	vocab := readVocab(svcconfig.Object(ctx, o.H.DB, a.TenantID, KeyThemeVocab))
	all := vocab["*"]
	in := searchthemes.Input{Name: p.Name, City: p.City, CountryCode: p.Country, Avoid: all.Avoid, MinMonthly: defaultMinMonthly}
	if all.MinMonthly > 0 {
		in.MinMonthly = all.MinMonthly
	}
	for _, po := range p.Offers {
		off := searchthemes.Offer{Name: po.Name, Description: po.Description, URL: po.URL, NearMe: true}
		if all.NearMe != nil {
			off.NearMe = *all.NearMe
		}
		if e, ok := vocabFor(vocab, po); ok {
			off.Terms, off.Avoid = e.Terms, e.Avoid
			if e.NearMe != nil {
				off.NearMe = *e.NearMe
			}
		}
		off.AI = o.suggestForm(ctx, a.TenantID, "search_theme", map[string]string{"offer": clip(po.Name, 120),
			"description": clip(po.Description, 500), "ad_name": p.Name, "goal": "leads",
			"search_terms": clip(strings.Join(off.Terms, "; "), 400), "avoid_words": clip(strings.Join(append(off.Avoid, in.Avoid...), "; "), 200)})
		page := ""
		if u, err := url.Parse(po.URL); err == nil && u.Scheme == "https" {
			page = po.URL
		}
		if ideas, err := ads.KeywordIdeas(ctx, a.ExternalID, p.Country, searchthemes.Seeds(off), page); err == nil {
			off.Ideas = ideas
		} else if o.Logger != nil {
			o.Logger.Info("auto-optimiser: keyword ideas not read; themes go without search volumes")
		}
		in.Offers = append(in.Offers, off)
	}
	return in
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
