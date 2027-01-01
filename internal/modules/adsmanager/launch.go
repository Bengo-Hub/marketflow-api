package adsmanager

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/bengobox/marketflow-api/internal/integrations/meta"
)

// Graph is the part of the Meta client a launch uses (faked in tests).
type Graph interface {
	CreateCampaign(ctx context.Context, token, actID string, in meta.CampaignInput) (*meta.CampaignResponse, error)
	CreateAdSet(ctx context.Context, token, actID string, in meta.AdSetInput) (string, error)
	UploadAdVideo(ctx context.Context, token, actID, fileURL, title string) (string, error)
	CreateAdCreative(ctx context.Context, token, actID string, in meta.CreativeInput) (string, error)
	CreateDynamicCreative(ctx context.Context, token, actID string, in meta.DynamicCreativeInput) (string, error)
	CreateAd(ctx context.Context, token, actID, name, adSetID, creativeID string) (string, error)
	// FindAd is the id of the ad with this name in an ad set, "" when there is none.
	FindAd(ctx context.Context, token, adSetID, name string) (string, error)
	CreateLeadForm(ctx context.Context, pageToken, pageID string, in meta.LeadFormInput) (string, error)
	GetAdReview(ctx context.Context, token, adID string) (*meta.AdReview, error)
	SetStatus(ctx context.Context, token, objectID, status string) error
	UpdateBudget(ctx context.Context, token, objectID string, u meta.BudgetUpdate) error
}

// Launch stages, kept in Campaign.metadata.launch.stage. Each Meta object id is saved the moment
// it exists, so a crash between steps resumes without creating a second campaign or ad.
const (
	StageCampaign = "campaign"
	StageAdSet    = "adset"
	StageVideo    = "video"
	StageCreative = "creative"
	StageAd       = "ad"
	StageExtras   = "extras"  // the extra creatives, one ad each in the same ad set
	StageReview   = "review"  // Meta is reviewing the PAUSED ad
	StageFunding  = "funding" // approved, waiting for the money to be in place
	StageLive     = "live"    // set ACTIVE
	StageFailed   = "failed"
)

// Plan is everything a launch needs, fixed when the owner confirms the quote.
type Plan struct {
	Name        string
	AdAccountID string // act_...
	Token       string
	Currency    string
	Budget      int64 // whole units: the total for the dates (BudgetTotal) or for Days (BudgetDaily)
	// BudgetMode is BudgetTotal (a lifetime budget, the default) or BudgetDaily, when DailyBudget
	// (whole units) is spent each day. A daily boost may have no End: it runs until it is paused.
	BudgetMode  string
	DailyBudget int64
	// Days is the quote's days: the run, or for a daily boost with no end the days it was quoted for.
	Days           int
	Start, End     time.Time
	Objective      string // the Meta objective of the goal (goal.go)
	PageID         string
	InstagramID    string
	WhatsAppNumber string
	Countries      []string
	Cities         []meta.GeoCity // near the business: replaces the countries when set
	AgeMin, AgeMax int
	VideoURL       string
	ThumbnailURL   string
	Message        string
	Headline       string
	Description    string // the line under the headline
	Link           string // for OUTCOME_TRAFFIC
	Welcome        string // WhatsApp greeting
	// OUTCOME_LEADS runs a Meta instant form (owner, 2026-11-10): made with the Page's token,
	// linked to the advertiser's privacy policy.
	PageToken  string
	PrivacyURL string
	// Extras are more approved creatives run as more ads in the same ad set, sharing its lifetime
	// budget (the approved total), so the optimiser can pause losers (away decision 23).
	Extras []Variant
	// CreativeFeatures are the Advantage+ creative features of the ads (nil: the defaults, empty:
	// opted out) and AdvantageAudience the ad set's Advantage+ audience (nil: Meta's default);
	// both follow the plan and the business's choice (owner, 2026-12-01, plan M2).
	CreativeFeatures  []string
	AdvantageAudience *bool
	// Interests are where the Advantage+ audience starts looking (adinterests).
	Interests []meta.Interest
	// Dynamic runs the boost as one Meta dynamic creative ad (dynamic.go) mixing the main video,
	// the extras and Hooks (the version's hook variants), optimised for PixelEvent on PixelID. It
	// applies only when dynamicOn; otherwise the extras run as their own ads as before.
	Dynamic    bool
	AssetID    string // the main video's Studio asset, kept on the dynamic feed
	Hooks      []string
	PixelID    string
	PixelEvent string
}

// Variant is one extra creative of a boost.
type Variant struct {
	// AssetID is the creative asset the extra was made from, kept on its ExtraState so the ad's
	// results reach that creative (the learning loop).
	AssetID      string
	VideoURL     string
	ThumbnailURL string
	Message      string
	Headline     string
}

// ExtraState is the launch progress of one extra creative.
type ExtraState struct {
	AssetID    string `json:"asset_id,omitempty"`
	VideoID    string `json:"meta_video_id,omitempty"`
	CreativeID string `json:"meta_creative_id,omitempty"`
	AdID       string `json:"meta_ad_id,omitempty"`
	Review     string `json:"review_status,omitempty"`
}

// State is the stored launch progress.
type State struct {
	Stage      string   `json:"stage"`
	CampaignID string   `json:"meta_campaign_id,omitempty"`
	AdSetID    string   `json:"meta_adset_id,omitempty"`
	VideoID    string   `json:"meta_video_id,omitempty"`
	FormID     string   `json:"meta_lead_form_id,omitempty"`
	CreativeID string   `json:"meta_creative_id,omitempty"`
	AdID       string   `json:"meta_ad_id,omitempty"`
	Review     string   `json:"review_status,omitempty"`
	Reasons    []string `json:"review_reasons,omitempty"`
	Error      string   `json:"error,omitempty"`
	// Said is Meta's own answer behind Error, nil when Error is not from Meta.
	Said *Said `json:"said,omitempty"`
	// FailedAt is the stage a failed launch stopped at, so Try again resumes there with what Meta
	// already made (the campaign, ad set and video are not made twice).
	FailedAt string    `json:"failed_at,omitempty"`
	Attempts int       `json:"attempts,omitempty"`
	NextAt   time.Time `json:"next_at,omitempty"`
	// MoveEnd: Try again moved the days (resumed), and the ad set on Meta still has the old end.
	MoveEnd bool `json:"move_end,omitempty"`
	PaidOK  bool `json:"paid_confirmed,omitempty"`
	// FundingSince is when the boost first waited for funds (Sprint 18 L29).
	FundingSince time.Time `json:"funding_since,omitempty"`
	// FundingSeen is what the last funding check read on Meta, for the Add funds step (L62).
	FundingSeen *FundingSeen `json:"funding_seen,omitempty"`
	// Extras follow Plan.Extras by index.
	Extras []ExtraState `json:"extras,omitempty"`
	// Dynamic is set when the ad set is made as a dynamic creative ad set; from then on the launch
	// stays dynamic (the extras' videos go into the one creative, with no ads of their own).
	Dynamic *DynamicState `json:"dynamic,omitempty"`
	LiveAt  time.Time     `json:"live_at,omitempty"`
	// LeadsSubscribed: the Page sends this app its form leads (lead_subscribe.go); LeadsError is
	// the last refusal, tried again on the next review poll.
	LeadsSubscribed bool   `json:"leads_subscribed,omitempty"`
	LeadsError      string `json:"leads_subscribe_error,omitempty"`
	// LeadsPolledAt is where the form poll (lead_poll.go) reads from next.
	LeadsPolledAt time.Time `json:"leads_polled_at,omitempty"`
}

// FundingSeen is the ad account's funding as last read from Meta while a boost waits for money:
// the balance when Meta shows one (prepaid accounts), what is still missing, and when it was read.
type FundingSeen struct {
	Funding   Funding   `json:"funding"`
	Balance   int64     `json:"balance"`   // whole units; 0 when Meta shows none
	Shortfall int64     `json:"shortfall"` // whole units still to add
	Currency  string    `json:"currency,omitempty"`
	At        time.Time `json:"at"`
}

// seenFrom records a fresh quote as the funding last seen.
func seenFrom(q Quote, now time.Time) *FundingSeen {
	return &FundingSeen{Funding: q.Funding, Balance: q.Balance, Shortfall: q.Shortfall, Currency: q.Currency, At: now.UTC()}
}

// Saver stores the state after every step.
type Saver func(ctx context.Context, st State) error

// FundingCheck re-reads the account's funding (the quote's Ready) just before going live.
type FundingCheck func(ctx context.Context) (bool, error)

// Launch limits.
const (
	MaxLaunchAttempts = 5
	ReviewPoll        = 5 * time.Minute
	FundingPoll       = time.Minute
	// After FundingFastFor of waiting, funds are checked every FundingPollSlow until the boost ends.
	FundingFastFor  = 30 * time.Minute
	FundingPollSlow = 15 * time.Minute
)

// needsOwner goes before Meta's words when it refuses every change until the account's owner acts.
const needsOwner = "Facebook wants the owner of this ad account to confirm it is really them. Open Meta Ads Manager on Facebook, follow its message, then press Try again. Facebook said: "

// refusedField is a request Meta will refuse again as it is (code 100): trying five times only delays
// the answer. Steps after the video still retry it, as a video in processing answers 100 too.
func refusedField(err error) (string, bool) {
	var ge *meta.GraphError
	if errors.As(err, &ge) && ge.Code == 100 {
		return ge.Message, true
	}
	return "", false
}

var goneOnMeta = regexp.MustCompile(`(?i)\b(archived|deleted) (ad ?sets?|campaigns?)\b`)

// archivedOnMeta reports Meta's answer that the campaign or ad set was archived or deleted ("Archived
// Ad Sets may only contain archived or deleted Ads"). No later try can change that answer.
func archivedOnMeta(msg string) bool { return goneOnMeta.MatchString(msg) }

// Step moves a launch forward until it has to wait (review, funding, a retry) or ends. It
// returns only a Saver error; Meta errors are kept on the state.
func Step(ctx context.Context, g Graph, p Plan, st State, now time.Time, funded FundingCheck, save Saver) (State, error) {
	if st.Stage == "" {
		st.Stage = StageCampaign
	}
	fail := func(msg string) (State, error) {
		if st.Stage != StageFailed {
			st.FailedAt = st.Stage
		}
		st.Stage, st.Error = StageFailed, msg
		return st, save(ctx, st)
	}
	// refusal is refusedField, with Meta's answer kept for the owner.
	refusal := func(err error) (string, bool) {
		st.Said = saidBy(err, st.Stage, now)
		return refusedField(err)
	}
	retry := func(err error) (State, error) {
		st.Said = saidBy(err, st.Stage, now)
		if meta.NeedsPerson(err) {
			return fail(needsOwner + err.Error())
		}
		if opensWhatsApp(p.Objective) && whatsAppMissing(err.Error()) {
			return fail(needsWhatsApp + err.Error())
		}
		if archivedOnMeta(err.Error()) {
			return fail("Its campaign was archived or deleted on Meta before the ad was finished. Press Try again and MarketFlow makes it again. " + err.Error())
		}
		st.Attempts++
		st.Error = err.Error()
		if st.Attempts >= MaxLaunchAttempts {
			return fail("gave up after " + fmt.Sprint(st.Attempts) + " tries: " + err.Error())
		}
		wait := time.Minute << (st.Attempts - 1)
		var ge *meta.GraphError
		if errors.As(err, &ge) && ge.RateLimited() {
			wait = time.Hour
		}
		st.NextAt = now.Add(wait)
		return st, save(ctx, st)
	}
	advance := func(next string) error {
		st.Stage, st.Attempts, st.Error, st.Said = next, 0, "", nil
		return save(ctx, st)
	}
	budget, err := ToMinor(p.Budget, p.Currency)
	if err != nil {
		return fail(err.Error())
	}
	var daily int64
	if p.BudgetMode == BudgetDaily {
		if daily, err = ToMinor(p.DailyBudget, p.Currency); err != nil || daily <= 0 {
			return fail("a daily boost needs a daily budget")
		}
	}
	if st.MoveEnd && st.AdSetID != "" && st.Stage != StageFailed {
		if err := g.UpdateBudget(ctx, p.Token, st.AdSetID, meta.BudgetUpdate{EndTime: p.End.UTC().Format(time.RFC3339)}); err != nil {
			return retry(err)
		}
		st.MoveEnd = false
		if err := save(ctx, st); err != nil {
			return st, err
		}
	}

	for {
		switch st.Stage {
		case StageCampaign:
			c, err := g.CreateCampaign(ctx, p.Token, p.AdAccountID, meta.CampaignInput{Name: p.Name, Objective: p.Objective, Status: "PAUSED"})
			if err != nil {
				if why, ok := refusal(err); ok {
					return fail("Meta did not accept the campaign: " + why)
				}
				return retry(err)
			}
			st.CampaignID = c.ID
			if err := advance(StageAdSet); err != nil {
				return st, err
			}
		case StageAdSet:
			in := meta.AdSetInput{Name: p.Name, CampaignID: st.CampaignID, LifetimeBudget: budget, Start: p.Start, End: p.End,
				PageID: p.PageID, Countries: p.Countries, Cities: p.Cities, AgeMin: p.AgeMin, AgeMax: p.AgeMax, AdvantageAudience: p.AdvantageAudience, Interests: p.Interests}
			if daily > 0 {
				// Per day: daily_budget instead of lifetime_budget; the end time stays when there is one.
				in.LifetimeBudget, in.DailyBudget = 0, daily
			}
			switch p.Objective {
			case outcomeEngagement, outcomeSales:
				in.OptimizationGoal, in.DestinationType, in.WhatsAppNumber = "CONVERSATIONS", "WHATSAPP", p.WhatsAppNumber
				in.AllAudiences = p.Objective == outcomeSales
			case outcomeLeads:
				in.OptimizationGoal, in.DestinationType = "LEAD_GENERATION", "ON_AD"
			default:
				in.OptimizationGoal = "LINK_CLICKS"
			}
			// The choice is kept before the call, so a retry makes the same kind of ad set.
			if st.Dynamic == nil && dynamicOn(p) {
				st.Dynamic = &DynamicState{}
			}
			if st.Dynamic != nil {
				// Meta's docs: a dynamic creative ad set of a traffic campaign optimises for
				// OFFSITE_CONVERSIONS, here the business's pixel event.
				in.DynamicCreative, in.OptimizationGoal = true, "OFFSITE_CONVERSIONS"
				in.PixelID, in.CustomEventType = p.PixelID, p.PixelEvent
			}
			id, err := g.CreateAdSet(ctx, p.Token, p.AdAccountID, in)
			if err != nil {
				if why, ok := refusal(err); ok && !whatsAppMissing(why) {
					return fail("Meta did not accept the audience, budget or goal of this ad: " + why)
				}
				return retry(err)
			}
			st.AdSetID = id
			if err := advance(StageVideo); err != nil {
				return st, err
			}
		case StageVideo:
			if st.VideoID == "" {
				id, err := g.UploadAdVideo(ctx, p.Token, p.AdAccountID, p.VideoURL, p.Name)
				if err != nil {
					return retry(err)
				}
				st.VideoID = id
				if st.Dynamic != nil {
					if err := save(ctx, st); err != nil {
						return st, err
					}
				}
			}
			if st.Dynamic != nil {
				// The extras' videos join the one dynamic creative, so they are uploaded here.
				if err := uploadExtras(ctx, g, p, &st, save); err != nil {
					if errors.Is(err, errSave) {
						return st, err
					}
					return retry(err)
				}
			}
			if err := advance(StageCreative); err != nil {
				return st, err
			}
		case StageCreative:
			if st.Dynamic != nil {
				in, err := dynamicCreativeInput(ctx, g, p, &st)
				if err != nil {
					return retry(err)
				}
				if _, err := meta.AssetFeedSpec(in); err != nil {
					return fail(err.Error())
				}
				id, err := g.CreateDynamicCreative(ctx, p.Token, p.AdAccountID, in)
				if err != nil {
					return retry(err)
				}
				st.CreativeID = id
				if err := advance(StageAd); err != nil {
					return st, err
				}
				continue
			}
			// The instant form is made once and saved before the creative, so a creative that must wait
			// for Meta's video processing never makes a second form.
			if p.Objective == outcomeLeads && st.FormID == "" {
				id, err := g.CreateLeadForm(ctx, p.PageToken, p.PageID, meta.LeadFormInput{
					Name: formName(p.Name, st.CampaignID), PrivacyURL: p.PrivacyURL, Questions: []string{"FULL_NAME", "PHONE", "EMAIL"},
					AskWhatsAppConsent: true, FollowUpURL: followUpURL(p)})
				if err != nil {
					if why, ok := refusal(err); ok {
						return fail("Meta did not accept the lead form: " + why)
					}
					return retry(err)
				}
				st.FormID = id
				if err := save(ctx, st); err != nil {
					return st, err
				}
			}
			thumb, err := thumbnailFor(ctx, g, p.Token, st.VideoID, p.ThumbnailURL)
			if err != nil {
				return retry(err)
			}
			id, err := g.CreateAdCreative(ctx, p.Token, p.AdAccountID, meta.CreativeInput{Name: p.Name, PageID: p.PageID,
				InstagramUserID: p.InstagramID, VideoID: st.VideoID, ThumbnailURL: thumb, Message: p.Message,
				Title: p.Headline, Description: p.Description, CTA: creativeCTA(p.Objective), Link: p.Link, WelcomeMessage: p.Welcome, LeadFormID: st.FormID, Features: p.CreativeFeatures})
			if err != nil {
				// A video Meta is still processing fails the creative; the retry waits for it.
				return retry(err)
			}
			st.CreativeID = id
			if err := advance(StageAd); err != nil {
				return st, err
			}
		case StageAd:
			id, err := makeAd(ctx, g, p, p.Name, st.AdSetID, st.CreativeID)
			if err != nil {
				return retry(err)
			}
			st.AdID = id
			// A dynamic ad set holds one ad: the extras are already in its creative.
			if len(p.Extras) > 0 && st.Dynamic == nil {
				if err := advance(StageExtras); err != nil {
					return st, err
				}
				continue
			}
			st.NextAt = now.Add(ReviewPoll)
			if err := advance(StageReview); err != nil {
				return st, err
			}
			return st, nil // review takes time; come back later
		case StageExtras:
			// One ad per extra creative in the same ad set, saved after each Meta call so a retry
			// resumes where it stopped.
			for len(st.Extras) < len(p.Extras) {
				st.Extras = append(st.Extras, ExtraState{})
			}
			for i, v := range p.Extras {
				x := &st.Extras[i]
				if x.AssetID == "" {
					x.AssetID = v.AssetID
				}
				if x.VideoID == "" {
					id, err := g.UploadAdVideo(ctx, p.Token, p.AdAccountID, v.VideoURL, p.Name)
					if err != nil {
						return retry(err)
					}
					x.VideoID = id
					if err := save(ctx, st); err != nil {
						return st, err
					}
				}
				if x.CreativeID == "" {
					thumb, err := thumbnailFor(ctx, g, p.Token, x.VideoID, v.ThumbnailURL)
					if err != nil {
						return retry(err)
					}
					v.ThumbnailURL = thumb
					in := extraCreativeInput(p, st, v, x.VideoID)
					id, err := g.CreateAdCreative(ctx, p.Token, p.AdAccountID, in)
					if err != nil {
						return retry(err)
					}
					x.CreativeID = id
					if err := save(ctx, st); err != nil {
						return st, err
					}
				}
				if x.AdID == "" {
					id, err := makeAd(ctx, g, p, p.Name+" "+strconv.Itoa(i+2), st.AdSetID, x.CreativeID)
					if err != nil {
						return retry(err)
					}
					x.AdID = id
					if err := save(ctx, st); err != nil {
						return st, err
					}
				}
			}
			st.NextAt = now.Add(ReviewPoll)
			if err := advance(StageReview); err != nil {
				return st, err
			}
			return st, nil
		case StageReview:
			if st.AdID == "" {
				// Meta once answered the ad's creation without an id (2026-12-28), and the review of
				// "no ad" failed until the launch gave up. The ad is what is missing: back to it.
				if err := advance(StageAd); err != nil {
					return st, err
				}
				continue
			}
			subscribeLeads(ctx, g, p, &st)
			// The extras first: a rejected extra is dropped, a pending one is waited for.
			for i := range st.Extras {
				x := &st.Extras[i]
				if x.AdID == "" || x.Review == "DISAPPROVED" || x.Review == "WITH_ISSUES" {
					continue
				}
				r, err := g.GetAdReview(ctx, p.Token, x.AdID)
				if err != nil {
					return retry(err)
				}
				x.Review = r.EffectiveStatus
				// Meta answered: earlier failed reads no longer count towards giving up. A review can
				// take a day of polls, and five faults spread over it are not five in a row.
				st.Attempts, st.Error, st.Said = 0, "", nil
				switch r.EffectiveStatus {
				case "PENDING_REVIEW", "IN_PROCESS", "PENDING_BILLING_INFO", "":
					st.NextAt = now.Add(ReviewPoll)
					return st, save(ctx, st)
				}
			}
			r, err := g.GetAdReview(ctx, p.Token, st.AdID)
			if err != nil {
				return retry(err)
			}
			st.Review, st.Attempts, st.Error, st.Said = r.EffectiveStatus, 0, "", nil
			switch r.EffectiveStatus {
			case "DISAPPROVED":
				st.Reasons, st.Said = r.Why(), saidInReview(r, now)
				return fail("Meta did not approve the ad: " + strings.Join(st.Reasons, "; "))
			case "PENDING_REVIEW", "IN_PROCESS", "PENDING_BILLING_INFO", "":
				st.NextAt = now.Add(ReviewPoll)
				return st, save(ctx, st)
			case "WITH_ISSUES":
				if st.Reasons, st.Said = r.Why(), saidInReview(r, now); len(st.Reasons) > 0 {
					return fail("Meta reports issues with the ad: " + strings.Join(st.Reasons, "; "))
				}
				return fail("Meta reports issues with the ad; open it in Ads Manager to see them")
			}
			// Back to the status it was created with (PAUSED), or PREAPPROVED: approved.
			st.NextAt = now
			if err := advance(StageFunding); err != nil {
				return st, err
			}
		case StageFunding:
			if !p.End.IsZero() && !p.End.After(now) {
				return fail("the boost's end date passed before it could start")
			}
			ok, err := funded(ctx)
			if err != nil {
				return retry(err)
			}
			if !ok && !st.PaidOK {
				st.Attempts, st.Error, st.Said = 0, "", nil // the account was read: earlier failed reads do not add up
				if st.FundingSince.IsZero() {
					st.FundingSince = now
				}
				poll := FundingPoll
				if now.Sub(st.FundingSince) >= FundingFastFor {
					poll = FundingPollSlow
				}
				st.NextAt = now.Add(poll)
				return st, save(ctx, st)
			}
			// Ads first (the main ad and every approved extra), then ad set, then campaign: nothing
			// delivers until the last switch.
			ids := []string{st.AdID}
			for _, x := range st.Extras {
				if x.AdID != "" && x.Review != "DISAPPROVED" && x.Review != "WITH_ISSUES" {
					ids = append(ids, x.AdID)
				}
			}
			for _, id := range append(ids, st.AdSetID, st.CampaignID) {
				if err := g.SetStatus(ctx, p.Token, id, "ACTIVE"); err != nil {
					return retry(err)
				}
			}
			st.LiveAt = now
			if err := advance(StageLive); err != nil {
				return st, err
			}
			return st, nil
		default: // live or failed
			return st, nil
		}
	}
}

// makeAd makes an ad in the launch's own ad set, or takes the one Meta already holds there under the
// same name: made by an earlier try whose answer carried no id or never arrived.
func makeAd(ctx context.Context, g Graph, p Plan, name, adSetID, creativeID string) (string, error) {
	id, err := g.FindAd(ctx, p.Token, adSetID, name)
	if err != nil || id != "" {
		return id, err
	}
	id, err = g.CreateAd(ctx, p.Token, p.AdAccountID, name, adSetID, creativeID)
	if err == nil && id == "" {
		err = errors.New("meta ad: no id came back")
	}
	return id, err
}

// creativeCTA is the call to action for a boost objective.
func creativeCTA(objective string) string {
	switch {
	case opensWhatsApp(objective):
		return "WHATSAPP_MESSAGE"
	case objective == outcomeLeads:
		return "SIGN_UP"
	}
	return "LEARN_MORE"
}

// extraCreativeInput is an extra creative: the boost's Page, link, form and greeting with the
// variant's own video, thumbnail and text (falling back to the boost's text when empty).
func extraCreativeInput(p Plan, st State, v Variant, videoID string) meta.CreativeInput {
	msg, title := v.Message, v.Headline
	if msg == "" {
		msg = p.Message
	}
	if title == "" {
		title = p.Headline
	}
	return meta.CreativeInput{Name: p.Name, PageID: p.PageID, InstagramUserID: p.InstagramID, VideoID: videoID,
		ThumbnailURL: v.ThumbnailURL, Message: msg, Title: title, CTA: creativeCTA(p.Objective), Link: p.Link,
		WelcomeMessage: p.Welcome, LeadFormID: st.FormID, Features: p.CreativeFeatures}
}

// followUpURL is where a lead form's thank-you button goes: the ad's own link, else the site its
// privacy policy is on.
func followUpURL(p Plan) string {
	if strings.HasPrefix(p.Link, "https://") {
		return p.Link
	}
	if u, err := url.Parse(p.PrivacyURL); err == nil && u.Scheme == "https" && u.Host != "" {
		return "https://" + u.Host + "/"
	}
	return ""
}
