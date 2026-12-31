package adcampaigns

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/bengobox/marketflow-api/internal/integrations/meta"
	"github.com/bengobox/marketflow-api/internal/modules/adsmanager"
	"github.com/bengobox/marketflow-api/internal/platform/adlinks"
)

// What is inside a Meta campaign. Its effective_status speaks for the campaign's own switch and its
// parents, never for the ads below it: a boost showed "Active" for a day with no ad in it
// (owner, 2026-12-30). Meta's own Ads Manager says "No ads" there and "Active" only when an ad runs
// (facebook.com/business/help/650774041651557, read 2026-12-31); each ad carries its own
// effective_status, issues_info and review feedback (Marketing API v27, Ad, same day).

// Codes of what the ads inside say, next to Meta's own.
const (
	codeNoAds  = "NO_ADS"
	codeAdsOff = "ADS_OFF"
)

const (
	// maxInsideReads bounds the extra reads of one account: one short call for each running campaign.
	maxInsideReads    = 20
	insideReadsAtOnce = 4
)

// lookInside corrects the running campaigns among rows by the ads in them, those nobody saw first. A
// read that fails leaves its row as Meta's campaign status has it.
func (s metaSource) lookInside(ctx context.Context, tok, act string, rows []Row) {
	var on []*Row
	for i := range rows {
		if rows[i].Status == StatusActive {
			on = append(on, &rows[i])
		}
	}
	sort.SliceStable(on, func(i, j int) bool { return on[i].Impressions == 0 && on[j].Impressions != 0 })
	if len(on) > maxInsideReads {
		on = on[:maxInsideReads]
	}
	var wg sync.WaitGroup
	sem := make(chan struct{}, insideReadsAtOnce)
	for _, r := range on {
		wg.Add(1)
		go func(r *Row) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			if ads, err := s.client.CampaignAds(ctx, tok, r.ExternalID); err == nil {
				judge(r, act, ads)
			}
		}(r)
	}
	wg.Wait()
}

// judge sets the row's status and fix from the campaign's ads. Archived and deleted ones do not count.
func judge(r *Row, act string, ads []meta.CampaignAd) {
	by := map[string][]meta.CampaignAd{}
	total := 0
	for _, a := range ads {
		if a.EffectiveStatus == "DELETED" || a.EffectiveStatus == "ARCHIVED" {
			continue
		}
		total++
		by[a.EffectiveStatus] = append(by[a.EffectiveStatus], a)
	}
	first := func(states ...string) string {
		for _, s := range states {
			if len(by[s]) > 0 {
				return s
			}
		}
		return ""
	}
	set := func(status string, f Fix) {
		r.Status = status
		f = guide(f)
		r.Fixes, r.StatusReasons, r.StatusCodes = []Fix{f}, []string{f.Title}, []string{f.Code}
	}
	bad := first("DISAPPROVED", "WITH_ISSUES")
	if total == 0 {
		set(StatusNotDelivering, Fix{Code: codeNoAds, Severity: sevBlocking, Title: "There is no ad in this campaign",
			Fix:  "The campaign is switched on, but nobody can see anything and nothing is spent.",
			Link: adlinks.MetaAds(act, r.ExternalID), LinkLabel: "Open the campaign's ads"})
		return
	}
	if len(by["ACTIVE"]) > 0 {
		if bad == "" {
			return
		}
		n := len(by["DISAPPROVED"]) + len(by["WITH_ISSUES"])
		f := problem(bad, act, r.ExternalID, by[bad])
		f.Severity = sevLimiting
		f.Title = fmt.Sprintf("%d of %d ads cannot run", n, total)
		set(StatusActive, f)
		return
	}
	if st := first("PENDING_REVIEW", "IN_PROCESS", "PREAPPROVED"); st != "" {
		f := metaStatusFixes[st]
		f.Code = st
		set(StatusInReview, f)
		return
	}
	if st := cmpFirst(first("PENDING_BILLING_INFO"), bad); st != "" {
		set(StatusNotDelivering, problem(st, act, r.ExternalID, by[st]))
		return
	}
	set(StatusNotDelivering, Fix{Code: codeAdsOff, Severity: sevBlocking, Title: "The campaign is on, but its ads are switched off",
		Fix:  "Nobody can see the ad until the ad set and the ad are switched on as well.",
		Link: adlinks.MetaAds(act, r.ExternalID), LinkLabel: "Open the campaign's ads"})
}

// problem is the fix of ads Meta stopped, with Meta's own reason when it gives one.
func problem(status, act, campaignID string, ads []meta.CampaignAd) Fix {
	f := metaStatusFixes[status]
	f.Code, f.Severity = status, sevBlocking
	f.Link, f.LinkLabel = metaFixPage(status, act, campaignID)
	var why []string
	seen := map[string]bool{}
	for _, a := range ads {
		for _, w := range a.Why() {
			if w = strings.TrimSpace(w); w != "" && !seen[w] {
				seen[w] = true
				why = append(why, w)
			}
		}
	}
	if len(why) > 0 {
		sort.Strings(why)
		f.Fix = "Meta says: " + clip(strings.Join(why, " "), 400)
	}
	return f
}

// metaFixPage is the page a state of a Meta campaign is corrected on.
func metaFixPage(status, act, campaignID string) (link, label string) {
	switch status {
	case "PENDING_BILLING_INFO":
		return adsmanager.BillingURL(act), "Open Meta billing"
	case "DISAPPROVED", "WITH_ISSUES", "ADSET_PAUSED":
		return adlinks.MetaAds(act, campaignID), "Open the campaign's ads"
	}
	return adlinks.MetaCampaign(act, campaignID), "Open in Meta Ads Manager"
}

func cmpFirst(v ...string) string { return firstNonEmpty(v...) }
