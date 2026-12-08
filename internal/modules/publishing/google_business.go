package publishing

import (
	"context"
	"errors"
	"regexp"
	"strings"

	"github.com/bengobox/marketflow-api/internal/integrations/gbp"
)

// GoogleBusiness posts an approved poster to the tenant's Google Business Profile as an update
// (growth plan Phase 6). Ordering keeps the Business Profile token, so the post goes through its
// service-key route (gbp.CreatePost); the job's account is MarketFlow's reference row
// (seo.AccountBusinessProfile), which holds no token. The caption's link becomes the post's
// button, since Google shows a button and not a link in the words. Google takes pictures here
// (the API makes no video posts), and its switch is publishing/google_business_enabled, on once
// Google grants the Business Profile API.
const GoogleBusiness = "google_business"

// FeatureGBPPosts is the plan feature for Business Profile posts (seo.FeatureGBPPosts).
const FeatureGBPPosts = "marketflow_gbp_posts"

// AccountGoogleBusiness is seo.AccountBusinessProfile (kept here to avoid an import cycle).
const AccountGoogleBusiness = "google_business_location"

// GBPPoster is the part of the gbp client the adapter uses.
type GBPPoster interface {
	CreatePost(ctx context.Context, tenant string, in gbp.PostInput) (gbp.Post, error)
}

// GoogleBusinessPosts is the adapter.
type GoogleBusinessPosts struct{ Client GBPPoster }

// NewGoogleBusiness is the adapter over ordering's routes.
func NewGoogleBusiness(c GBPPoster) *GoogleBusinessPosts { return &GoogleBusinessPosts{Client: c} }

func (g *GoogleBusinessPosts) Platform() string { return GoogleBusiness }

var errGBPVideo = errors.New("Google Business Profile takes pictures here; post a poster of this ad instead")

func (g *GoogleBusinessPosts) Start(context.Context, Account, Video, Post) (UploadState, error) {
	return UploadState{}, errGBPVideo
}
func (g *GoogleBusinessPosts) Upload(context.Context, Account, Video, UploadState) (UploadState, error) {
	return UploadState{}, errGBPVideo
}
func (g *GoogleBusinessPosts) Finish(context.Context, Account, Post, UploadState) (UploadState, error) {
	return UploadState{}, errGBPVideo
}
func (g *GoogleBusinessPosts) Status(context.Context, Account, UploadState) (Result, error) {
	return Result{Done: true, Error: errGBPVideo.Error()}, nil
}

// PostPhoto publishes the poster with the caption and the action link as the button. A refusal
// that waits for Google (no API access) or a missing connection fails the post with its reason;
// anything else is returned for the runner's backoff.
func (g *GoogleBusinessPosts) PostPhoto(ctx context.Context, acct Account, v Video, p Post) (Result, error) {
	summary, link := splitLink(p.Caption)
	in := gbp.PostInput{TopicType: "STANDARD", Summary: clipCaption(summary, gbpMaxSummary), MediaURL: v.URL}
	if link != "" {
		in.CTA = &gbp.PostCTA{ActionType: actionFor(link), URL: link}
	}
	post, err := g.Client.CreatePost(ctx, acct.TenantID, in)
	switch {
	case gbp.NotApproved(err):
		return Result{Done: true, Error: "waiting for Google to grant Business Profile access; post again once it is approved"}, nil
	case gbp.NotConnected(err):
		return Result{Done: true, Error: "the Business Profile connection in ordering needs attention; reconnect it there"}, nil
	case err != nil:
		return Result{}, err
	}
	return Result{Done: true, Published: true, ExternalID: post.ID(), Permalink: post.SearchURL}, nil
}

// gbpMaxSummary is Google's limit on a post's words.
const gbpMaxSummary = 1500

var linkRe = regexp.MustCompile(`https://[^\s]+`)

// splitLink takes the first https link out of the caption (the platform's action link) and
// returns the words without it.
func splitLink(caption string) (string, string) {
	loc := linkRe.FindStringIndex(caption)
	if loc == nil {
		return strings.TrimSpace(caption), ""
	}
	link := strings.TrimRight(caption[loc[0]:loc[1]], ".,;:!?)")
	rest := caption[:loc[0]] + caption[loc[1]:]
	lines := []string{}
	for _, l := range strings.Split(rest, "\n") {
		t := strings.TrimSpace(l)
		// The line that only led to the link ("Book here:") goes with it: the button says it.
		if t == "" || strings.Trim(t, ":-–>👉 ") == "" || strings.HasSuffix(t, ":") {
			continue
		}
		lines = append(lines, l)
	}
	return strings.TrimSpace(strings.Join(lines, "\n")), link
}

// actionFor is the button that fits the link: a booking page books, anything else learns more.
func actionFor(link string) string {
	if strings.Contains(link, "/book/") || strings.Contains(link, "/book?") {
		return "BOOK"
	}
	return "LEARN_MORE"
}

func clipCaption(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return strings.TrimSpace(string(r[:n-1])) + "…"
}
