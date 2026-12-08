package httpapi

import (
	"net/http"

	"github.com/go-chi/chi/v5"
)

// SEOHandlers are growth plan Phase 6's routes (seo module): search terms, the Business Profile
// link and numbers, Google reviews and their replies, search terms as ad themes.
type SEOHandlers struct {
	Insights           http.HandlerFunc
	LinkProfile        http.HandlerFunc
	UnlinkProfile      http.HandlerFunc
	ProfilePerformance http.HandlerFunc
	ListReviews        http.HandlerFunc
	SaveDraft          http.HandlerFunc
	SendReply          http.HandlerFunc
	Redraft            http.HandlerFunc
	ReviewSettings     http.HandlerFunc
	SearchThemes       http.HandlerFunc
	// IndexNowKey is public: the UI serves the key file IndexNow reads.
	IndexNowKey http.HandlerFunc
}

// Plan features of the seo routes (subscriptions-api catalogue, decision 272).
const (
	featureSearchInsights = "marketflow_search_insights"
	featureReviewReplies  = "marketflow_review_autoreply"
	featureSearchTermsAds = "marketflow_search_terms_ads"
)

// mountSEO adds the tenant routes under /seo; planFeature is the router's plan gate.
func mountSEO(r chi.Router, h SEOHandlers, planFeature func(codes ...string) func(http.Handler) http.Handler) {
	if h.Insights == nil {
		return
	}
	r.Route("/seo", func(r chi.Router) {
		insights := planFeature(featureSearchInsights)
		r.With(insights).Get("/insights", h.Insights)
		r.With(insights).Post("/business-profile/link", h.LinkProfile)
		r.Delete("/business-profile/link", h.UnlinkProfile)
		r.With(insights).Get("/business-profile/performance", h.ProfilePerformance)
		r.With(insights).Get("/reviews", h.ListReviews)
		replies := planFeature(featureReviewReplies)
		r.With(replies).Put("/reviews/settings", h.ReviewSettings)
		r.With(replies).Put("/reviews/{id}/draft", h.SaveDraft)
		r.With(replies).Post("/reviews/{id}/send", h.SendReply)
		r.With(replies).Post("/reviews/{id}/redraft", h.Redraft)
		if h.SearchThemes != nil {
			r.With(planFeature(featureSearchTermsAds)).Get("/search-themes", h.SearchThemes)
		}
	})
}
