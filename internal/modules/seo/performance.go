package seo

import (
	"context"
	"net/http"
	"sort"
	"time"

	"github.com/bengobox/marketflow-api/internal/httpapi"
	"github.com/bengobox/marketflow-api/internal/integrations/gbp"
)

// ProfilePerformance is the Business Profile's numbers beside the search terms: totals for the
// last 28 days per metric (calls, direction requests, website clicks, impressions) and last
// month's search keywords.
type ProfilePerformance struct {
	From     string           `json:"from"`
	To       string           `json:"to"`
	Totals   map[string]int64 `json:"totals"`
	Keywords []gbp.Keyword    `json:"keywords"`
	State    string           `json:"state"`
	Message  string           `json:"message,omitempty"`
}

// keywordPages bounds the keyword pages read per request; keywordTop the keywords returned.
const (
	keywordPages = 3
	keywordTop   = 25
)

// GetProfilePerformance godoc
// @Summary The Business Profile's last 28 days and last month's search keywords
// @Description Read from Google through the connection. state is connected, not_connected, waiting_google
// @Description (Google has not granted API access; not retried) or unavailable.
// @Tags SEO
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Success 200 {object} seo.ProfilePerformance
// @Security bearerAuth
// @Router /seo/business-profile/performance [get]
func (h *Handler) GetProfilePerformance(w http.ResponseWriter, r *http.Request) {
	tid, ok := tenantOf(w, r)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	out := ProfilePerformance{Totals: map[string]int64{}, Keywords: []gbp.Keyword{}, State: ProfileConnected}
	if a, err := linkedProfile(ctx, h.DB, tid); err != nil || a == nil || h.GBP == nil {
		out.State, out.Message = ProfileNotConnected, "Connect your Business Profile and pick your location to see its numbers."
		httpapi.JSON(w, http.StatusOK, out)
		return
	}
	perf, err := h.GBP.Performance(ctx, tid.String(), time.Time{}, time.Time{})
	if err != nil {
		out.State, out.Message = profileErrState(err)
		httpapi.JSON(w, http.StatusOK, out)
		return
	}
	out.From, out.To, out.Totals = perf.From, perf.To, Totals(perf)
	now := time.Now().UTC()
	first := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	from, to := first.AddDate(0, -1, 0), first.AddDate(0, 0, -1)
	token := ""
	for i := 0; i < keywordPages; i++ {
		page, err := h.GBP.Keywords(ctx, tid.String(), from, to, token)
		if err != nil {
			break // the numbers above still stand
		}
		out.Keywords = append(out.Keywords, page.Keywords...)
		if token = page.NextPageToken; token == "" {
			break
		}
	}
	sort.SliceStable(out.Keywords, func(i, k int) bool { return out.Keywords[i].Value > out.Keywords[k].Value })
	if len(out.Keywords) > keywordTop {
		out.Keywords = out.Keywords[:keywordTop]
	}
	httpapi.JSON(w, http.StatusOK, out)
}

// Totals sums each metric's days.
func Totals(p gbp.Performance) map[string]int64 {
	out := make(map[string]int64, len(p.Metrics))
	for m, days := range p.Metrics {
		var n int64
		for _, d := range days {
			n += d.Value
		}
		out[m] = n
	}
	return out
}

// profileErrState is the page's state for a Business Profile error.
func profileErrState(err error) (string, string) {
	switch {
	case gbp.NotApproved(err):
		return ProfileWaitingGoogle, "Waiting for Google access."
	case gbp.NotConnected(err):
		return ProfileNotConnected, "Your Business Profile connection needs attention: connect it again or pick your location."
	}
	return ProfileUnavailable, "The Business Profile could not be read just now."
}
