package adsetup

import (
	"net/url"
	"regexp"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/integrations/google"
	"github.com/bengobox/marketflow-api/internal/platform/adlinks"
)

// How the campaign page shows the optimiser's log (owner, 2026-11-30): one record per change key
// with its current status, the final failure reason when it failed and the earlier tries folded
// under it; and, for anything the owner has to do in Google Ads, the steps with links that open
// the exact page in the right account.

// groupChanges folds the log (newest first) into one record per key. The newest row of a key is
// the record (its id is what Undo, Approve and Dismiss act on); older rows that failed or waited
// as a manual step become its attempts, and older rows in any other state are history the record
// already supersedes. Records come back newest try first.
func groupChanges(rows []Change) []Change {
	// One issue per card (issueKey): its newest try is the record, every other row of the issue
	// (refused, dismissed, an older variant) is folded into the record's history.
	var order []string
	byIssue := map[string][]Change{}
	for _, c := range rows {
		k := issueKey(c)
		if _, ok := byIssue[k]; !ok {
			order = append(order, k)
		}
		byIssue[k] = append(byIssue[k], c)
	}
	out := make([]Change, 0, len(order))
	for _, k := range order {
		list := byIssue[k]
		best := 0
		for i, c := range list {
			if c.when().After(list[best].when()) {
				best = i
			}
		}
		rec := list[best]
		rec.Group = k
		for i, c := range list {
			if i == best {
				continue
			}
			rec.Attempts = foldAttempt(rec.Attempts, Attempt{At: c.when(), Status: c.Status, Error: firstNonEmptyS(c.Error, strings.Join(c.Points, "; "))})
			for _, x := range c.Attempts {
				rec.Attempts = foldAttempt(rec.Attempts, x)
			}
		}
		out = append(out, rec)
	}
	slices.SortStableFunc(out, func(x, y Change) int { return y.when().Compare(x.when()) })
	return out
}

// show makes a record ready for the campaign page: the steps and links of its platform, plain words
// for a refusal and picture links that open.
func (h *Handler) show(c *Change, customerID string, tid uuid.UUID) {
	guide(c, customerID)
	if c.Status == ChangeFailed {
		if rest, ok := strings.CutPrefix(c.Title, "Added "); ok {
			c.Title = "Could not add " + rest
		}
	}
	c.Error = plainAnswer(c.Error)
	for i := range c.Attempts {
		c.Attempts[i].Error = plainAnswer(c.Attempts[i].Error)
	}
	for i, m := range c.Media {
		key := storedKey(m.URL, tid)
		if key == "" || h.Links == nil {
			continue
		}
		if l := h.Links(tid, []string{key}); len(l) == 1 {
			c.Media[i].URL = l[0]
		}
	}
	c.Undo = nil // resource names stay on the server
}

// googleAnswer is a refusal of the Google Ads API that says only where in the request it was.
var googleAnswer = regexp.MustCompile(`^google ads \d+: [^()]*\((\w+) at [\w.\[\]]+\)$`)

// plainAnswer says a refusal of the Google Ads API in words an owner can use. Any other text stays.
func plainAnswer(e string) string {
	m := googleAnswer.FindStringSubmatch(e)
	switch {
	case m == nil:
		return e
	case m[1] == "RESOURCE_LIMIT":
		return "Google takes a limited number of each kind of asset, and this was more than the places left. Press Try again: MarketFlow sends only as many as fit."
	}
	return "Google did not accept it. Google's reason: " + strings.ToLower(strings.ReplaceAll(m[1], "_", " ")) + "."
}

// storedKey is the storage key behind a signed link to one of the business's own files, "" for any
// other address. A signed link ends within the hour, the file stays.
func storedKey(raw string, tid uuid.UUID) string {
	u, err := url.Parse(raw)
	if err != nil || !u.Query().Has("X-Amz-Signature") {
		return ""
	}
	own := "marketflow/" + tid.String() + "/"
	_, rest, ok := strings.Cut(u.Path, "/"+own)
	if !ok || rest == "" {
		return ""
	}
	return own + rest
}

// businessProfileRefusal is Google's answer when an asset group sends its clicks to the linked
// Business Profile: Final URL must stay empty there (asset_group.final_urls VALUE_MUST_BE_UNSET).
func businessProfileRefusal(msg string) bool {
	return strings.Contains(msg, "VALUE_MUST_BE_UNSET")
}

const (
	// leadFormTermsCode is Google's error until the lead form terms are accepted.
	leadFormTermsCode = "LEAD_FORM_MISSING_AGREEMENT"
	// secondFormRefused starts the error of a form Google refused beside one made by hand.
	secondFormRefused = "a form made by hand is already there: "
)

// leadFormTermsRefusal is Google's answer until the lead form terms are accepted in Google Ads.
func leadFormTermsRefusal(msg string) bool {
	return strings.Contains(msg, leadFormTermsCode)
}

// keyPart is the n-th ":" part of a change key ("google_lead_page:6777:https..." part 1 is 6777).
func keyPart(key string, n int) string {
	parts := strings.SplitN(key, ":", n+2)
	if len(parts) <= n {
		return ""
	}
	return parts[n]
}

// groupOf is the asset group a change is about.
func groupOf(c Change) string {
	if c.AssetGroupID != "" {
		return c.AssetGroupID
	}
	switch c.Kind {
	case KindLeadPage, KindGroupAssets:
		return keyPart(c.Key, 1)
	}
	return ""
}

// newPage is the lead page a lead page change sends clicks to.
func newPage(c Change) string {
	for _, p := range c.Points {
		if s, ok := strings.CutPrefix(p, "Now: "); ok {
			return s
		}
	}
	return ""
}

// groupName is the asset group's name from the change's title (the part in quotes).
func groupName(title string) string {
	if _, rest, ok := strings.Cut(title, "\""); ok {
		if name, _, ok := strings.Cut(rest, "\""); ok {
			return name
		}
	}
	return "the asset group"
}

// businessProfileSteps are the owner's steps when an asset group sends its clicks to the linked
// Business Profile. Google shows no unlink control and no Final URL on such a group (checked by
// the owner, 2026-11-30), so the way out is a new asset group with the lead page as Final URL.
func businessProfileSteps(page, oldGroup string) []string {
	target := "your lead page"
	if page != "" {
		target = page
	}
	return []string{
		"Optional first check: open Campaign settings and look for a Business Profile or ad destination option. If you can choose your website there, choose it, then skip to the last step.",
		"Open Asset groups and press the plus button, New asset group.",
		"Set Final URL to " + target + ". When Google offers to copy the texts, pictures and videos from \"" + oldGroup + "\", accept. Do not link the business profile.",
		"Publish the new asset group. Once it shows Eligible, pause \"" + oldGroup + "\".",
		"Open Campaign settings, Additional settings, Final URL expansion, and choose to send traffic to the URLs you provided. MarketFlow also turns it off on its next check once the new group uses the lead page.",
	}
}

// guide adds the steps and the exact Google Ads links to a change for the campaign page.
// customerID is the Google Ads account; "" leaves the links out.
func guide(c *Change, customerID string) {
	if customerID == "" {
		return
	}
	camp, gid := c.CampaignID, groupOf(*c)
	switch c.Kind {
	case KindLeadPage:
		if c.Status == ChangeManual || (c.Status == ChangeFailed && businessProfileRefusal(c.Error)) {
			name := groupName(c.Title)
			c.Status, c.CanUndo = ChangeManual, false
			c.Title = "Send the clicks of \"" + name + "\" to your lead page (a step in Google Ads)"
			if !strings.HasPrefix(c.Error, replaceRefused) {
				c.Error = "Google sends the clicks of \"" + name + "\" to your linked Business Profile, so its Final URL cannot be set, by MarketFlow or in Google Ads, and MarketFlow will not try again. Approve lets MarketFlow create a new asset group with your lead page and the same assets (it pauses the old one once Google shows the new one as Eligible), or follow the steps yourself."
			}
			c.Steps = businessProfileSteps(newPage(*c), name)
			c.Links = []Link{
				{Label: "Asset groups", URL: adlinks.GoogleAssetGroups(customerID, camp)},
				{Label: "Old asset group", URL: adlinks.GoogleAssetGroup(customerID, camp, gid)},
				{Label: "Campaign settings", URL: adlinks.GoogleCampaignSettings(customerID, camp)},
			}
			if gid != "" && camp != "" {
				// MarketFlow can make the new asset group itself once the owner approves.
				c.ApproveLabel = replaceLabel
			}
			return
		}
		if newRN, _ := c.Undo["new_group"].(string); newRN != "" && camp != "" {
			c.Links = []Link{
				{Label: "New asset group", URL: adlinks.GoogleAssetGroup(customerID, camp, google.GroupIDOf(newRN))},
				{Label: "Old asset group", URL: adlinks.GoogleAssetGroup(customerID, camp, gid)},
				{Label: "Campaign settings", URL: adlinks.GoogleCampaignSettings(customerID, camp)},
			}
			return
		}
		if gid != "" && camp != "" {
			c.Links = []Link{{Label: "Open the asset group", URL: adlinks.GoogleAssetGroup(customerID, camp, gid)}}
		}
	case KindLeadForm:
		if c.Status == ChangeFailed && leadFormTermsRefusal(c.Error) {
			c.Error = "Google Ads account " + dashed(customerID) + " has not accepted Google's lead form terms yet. Only you can accept them, once for the account. Until then your lead page collects the leads."
			c.Steps = []string{
				"Open the campaign's assets in Google Ads with the link below. Check that the account number at the top is " + dashed(customerID) + ".",
				"Press the plus button, then Lead form, and fill in the form. Short texts will do.",
				"Google shows its lead form terms at the last step only. Accept them and press Save. A form that is not saved does not count as accepted.",
				"Come back here and press Try again. MarketFlow then adds its own form, and its leads arrive in MarketFlow.",
				"Remove the form you made by hand: its leads stay in Google Ads.",
			}
		} else if msg, ok := strings.CutPrefix(c.Error, secondFormRefused); ok && c.Status == ChangeFailed {
			c.Error = "The campaign holds a lead form made by hand, and Google did not take MarketFlow's form beside it (" + msg + "). Leads of the form made by hand stay in Google Ads."
			c.Steps = []string{
				"Open the campaign's assets in Google Ads and remove the lead form you made by hand.",
				"Come back here and press Try again. MarketFlow then adds its own form, and its leads arrive in MarketFlow.",
			}
		}
		if camp != "" {
			c.Links = []Link{{Label: "Campaign assets", URL: adlinks.GoogleCampaignAssets(customerID, camp)}}
		}
	case KindSitelinks, KindCallouts, KindLogos:
		if camp != "" {
			c.Links = []Link{{Label: "Campaign assets", URL: adlinks.GoogleCampaignAssets(customerID, camp)}}
		}
	case KindGroupAssets:
		if gid != "" && camp != "" {
			c.Links = []Link{{Label: "Open the asset group", URL: adlinks.GoogleAssetGroup(customerID, camp, gid)}}
		}
	case KindAdVideo:
		if camp != "" {
			c.Links = []Link{{Label: "Asset groups", URL: adlinks.GoogleAssetGroups(customerID, camp)}}
		}
	case KindAutomation:
		if camp != "" {
			c.Links = []Link{{Label: "Campaign settings", URL: adlinks.GoogleCampaignSettings(customerID, camp)}}
		}
	case KindRecommendation, KindRecAssets:
		c.Links = []Link{{Label: "Google's recommendations", URL: adlinks.GoogleRecommendations(customerID, camp)}}
	case KindConversions:
		c.Links = []Link{{Label: "Conversions", URL: adlinks.GoogleConversions(customerID)}}
	case KindLeadFunnel:
		c.Links = funnelLinks(*c, customerID)
	}
}
