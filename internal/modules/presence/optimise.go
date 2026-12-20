package presence

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/integrations/gbp"
	"github.com/bengobox/marketflow-api/internal/modules/tenant/metastore"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
)

// The Business Profile optimiser (owner, 2026-12-16) scores the profile against Google's own
// advice (support.google.com/business/answer/7091: complete details, hours kept current, photos,
// services, posts) and does what the business has allowed:
//   - automatic sync on (KeyAutosync, its plan feature): adds the brand's offers as services and
//     drafts a fresh description every quarter, which a person approves;
//   - weekly post on (KeyWeeklyPost, the posts plan feature): writes one update a week from the
//     offers, last month's search terms and the next holiday.
//
// Holiday hours are never guessed: a person says closed, the usual hours or other hours. A
// service is offered to Google once, so one the owner removes there stays removed. Only the score
// and these flags are stored, never Google's content, which its policy lets us keep for 30 days.

// MetaOptimise is the tenant metadata key of the optimiser's state.
const MetaOptimise = "presence_google"

// Settings and limits.
const (
	KeyWeeklyPost = "presence.weekly_post"
	// FeaturePosts is seo.FeatureGBPPosts (kept here to avoid an import).
	FeaturePosts = "marketflow_gbp_posts"

	postEvery        = 7 * 24 * time.Hour
	describeEvery    = 90 * 24 * time.Hour
	holidayDays      = 30
	wantPhotos       = 3
	maxServiceRunes  = 80
	maxNewServices   = 10
	maxPostRunes     = 1500
	searchTermsShown = 10
	// optimiseCalls is the most platform calls one run makes.
	optimiseCalls = 6
)

// HealthItem is one piece of Google's advice.
type HealthItem struct {
	Key    string `json:"key"`
	Label  string `json:"label"`
	Points int    `json:"points"`
	Done   bool   `json:"done"`
	Advice string `json:"advice,omitempty"`
}

// HolidayView is a coming holiday and what was decided for it.
type HolidayView struct {
	Holiday
	Choice string `json:"choice,omitempty"` // closed, usual, hours; "" waits for a person
}

// Optimisation is the optimiser's last result.
type Optimisation struct {
	CheckedAt time.Time     `json:"checked_at"`
	Score     int           `json:"score"` // 0 to 100
	Items     []HealthItem  `json:"items"`
	Holidays  []HolidayView `json:"holidays"`
	// GoogleChanged and Pending are Google's own notices about the profile.
	GoogleChanged bool   `json:"google_changed,omitempty"`
	Pending       bool   `json:"pending,omitempty"`
	MapsURL       string `json:"maps_url,omitempty"`
	// NewServices are offers the profile does not show yet.
	NewServices []string `json:"new_services"`
	Error       string   `json:"error,omitempty"`

	LastPostAt    *time.Time `json:"last_post_at,omitempty"`
	LastPostError string     `json:"last_post_error,omitempty"`
	// Offered are the services sent to Google before, by lower-case name.
	Offered []string `json:"offered,omitempty"`
	// Choices are the decisions on holidays, by date.
	Choices map[string]string `json:"choices,omitempty"`
}

// Profiles is the part of the Business Profile client the optimiser uses (gbp.Client).
type Profiles interface {
	Location(ctx context.Context, tenant string) (gbp.Location, error)
	UpdateLocation(ctx context.Context, tenant string, in gbp.LocationUpdate) (gbp.Location, error)
	PhotoCount(ctx context.Context, tenant string) (int, error)
	Posts(ctx context.Context, tenant, pageToken string) (gbp.PostPage, error)
	CreatePost(ctx context.Context, tenant string, in gbp.PostInput) (gbp.Post, error)
	Keywords(ctx context.Context, tenant string, from, to time.Time, pageToken string) (gbp.KeywordPage, error)
}

// Holiday choices.
const (
	HolidayClosed = "closed"
	HolidayUsual  = "usual"
	HolidayHours  = "hours"
)

// Errors.
var (
	ErrNoProfile = errors.New("the Business Profile connection is not set up on this server")
	ErrHoliday   = errors.New("choose closed, usual or hours for a date in the next 30 days; hours need an opening and a closing time")
)

// Allowed is what the optimiser may do by itself.
type Allowed struct{ Sync, Post bool }

// ReadOptimisation is the stored result; ok is false before the first run. Its lists are never
// null, because the page reads their length.
func ReadOptimisation(t *ent.Tenant) (Optimisation, bool) {
	var o Optimisation
	raw, ok := t.Metadata[MetaOptimise]
	if ok && remarshal(raw, &o) != nil {
		o, ok = Optimisation{}, false
	}
	if o.Items == nil {
		o.Items = []HealthItem{}
	}
	if o.Holidays == nil {
		o.Holidays = []HolidayView{}
	}
	if o.NewServices == nil {
		o.NewServices = []string{}
	}
	return o, ok
}

// weeklyPost reports the weekly post: the setting on and the plan feature granted.
func (s *Service) weeklyPost(ctx context.Context, tid uuid.UUID) bool {
	return strings.EqualFold(strings.TrimSpace(svcconfig.Value(ctx, s.DB, tid, KeyWeeklyPost)), "on") &&
		s.Gate != nil && s.Gate(ctx, tid, FeaturePosts)
}

// Optimise reads the profile, does what is allowed and stores the result.
func (s *Service) Optimise(ctx context.Context, tid uuid.UUID, may Allowed) (Optimisation, error) {
	return s.optimise(ctx, tid, may, nil)
}

func (s *Service) optimise(ctx context.Context, tid uuid.UUID, may Allowed, c *counter) (Optimisation, error) {
	if s.Google == nil {
		return Optimisation{}, ErrNoProfile
	}
	t, p, err := s.Profile(ctx, tid)
	if err != nil {
		return Optimisation{}, err
	}
	o, _ := ReadOptimisation(t)
	now := s.now().UTC()
	o.CheckedAt, o.Error = now, ""

	var loc gbp.Location
	var photos int
	var posts gbp.PostPage
	err = withRetry(ctx, s.Sleep, func() error {
		c.add()
		var err error
		loc, err = s.Google.Location(ctx, tid.String())
		return asProfileErr(err)
	})
	if err != nil {
		o.Error = plainError(err)
		return o, s.saveOptimisation(ctx, tid, o)
	}
	c.add()
	photos, photoErr := s.Google.PhotoCount(ctx, tid.String())
	c.add()
	posts, postErr := s.Google.Posts(ctx, tid.String(), "")

	var offers []string
	if s.Offers != nil {
		offers = s.Offers(ctx, tid)
	}
	o.NewServices = newServices(loc, offers, o.Offered)
	if may.Sync && len(o.NewServices) > 0 && loc.Metadata.CanModifyServiceList {
		in := gbp.LocationUpdate{}
		for _, n := range o.NewServices {
			in.Services = append(in.Services, gbp.ServiceInput{Name: n})
		}
		c.add()
		if after, err := s.Google.UpdateLocation(ctx, tid.String(), in); err != nil {
			o.Error = "services not added: " + plainError(asProfileErr(err))
		} else {
			for _, n := range o.NewServices {
				o.Offered = append(o.Offered, strings.ToLower(n))
			}
			loc, o.NewServices = after, []string{}
		}
	}
	if may.Sync {
		if err := s.refreshDescription(ctx, tid, p, offers, now); err != nil && o.Error == "" {
			o.Error = "a fresh description was not drafted: " + plainError(err)
		}
	}

	last := newest(posts)
	if o.LastPostAt != nil && o.LastPostAt.After(last) {
		last = *o.LastPostAt
	}
	holidays := UpcomingHolidays(p.country, now, holidayDays)
	if may.Post && postErr == nil && loc.Metadata.HasVoiceOfMerchant && now.Sub(last) >= postEvery {
		if err := s.post(ctx, tid, p, offers, holidays, now, c); err != nil {
			o.LastPostError = plainError(asProfileErr(err))
		} else {
			o.LastPostAt, o.LastPostError, last = &now, "", now
		}
	}

	o.GoogleChanged, o.Pending, o.MapsURL = loc.Metadata.HasGoogleUpdated, loc.Metadata.HasPendingEdits, loc.Metadata.MapsURI
	o.Holidays = holidayViews(holidays, loc, o.Choices)
	o.Choices = currentChoices(o.Choices, now)
	o.Items = health(loc, healthInput{photos: photos, photosRead: photoErr == nil, lastPost: last, postsRead: postErr == nil,
		holidays: o.Holidays, newServices: o.NewServices, now: now})
	o.Score = score(o.Items)
	return o, s.saveOptimisation(ctx, tid, o)
}

func (s *Service) saveOptimisation(ctx context.Context, tid uuid.UUID, o Optimisation) error {
	return metastore.SetKeys(ctx, s.DB, tid, map[string]any{MetaOptimise: o})
}

// asProfileErr reads the shared client's error as the presence one, which withRetry and plainError
// know.
func asProfileErr(err error) error {
	if err == nil {
		return nil
	}
	return profileErr(err)
}

// serviceName is an offer's name as a service: the words before a dash, colon, bracket or price.
func serviceName(offer string) string {
	n := strings.Join(strings.Fields(offer), " ")
	for _, sep := range []string{" - ", " – ", " — ", ": ", " (", " @", " KES", " Ksh", " from "} {
		if i := strings.Index(strings.ToLower(n), strings.ToLower(sep)); i > 0 {
			n = n[:i]
		}
	}
	n = strings.Trim(n, " .,;:-")
	if utf8.RuneCountInString(n) < 3 || utf8.RuneCountInString(n) > maxServiceRunes {
		return ""
	}
	return n
}

// newServices are the offers that are not on the profile and were not sent before.
func newServices(loc gbp.Location, offers, offered []string) []string {
	have := map[string]bool{}
	for _, n := range offered {
		have[strings.ToLower(n)] = true
	}
	for _, it := range loc.ServiceItems {
		if it.FreeForm != nil {
			have[strings.ToLower(strings.TrimSpace(it.FreeForm.Label.DisplayName))] = true
		}
	}
	out := []string{}
	for _, raw := range offers {
		n := serviceName(raw)
		if k := strings.ToLower(n); n != "" && !have[k] && len(out) < maxNewServices {
			have[k] = true
			out = append(out, n)
		}
	}
	return out
}

func newest(p gbp.PostPage) time.Time {
	var out time.Time
	for _, x := range p.LocalPosts {
		if at, err := time.Parse(time.RFC3339, x.CreateTime); err == nil && at.After(out) && x.State != "REJECTED" {
			out = at
		}
	}
	return out
}

// refreshDescription drafts a new long bio when the approved one is a quarter old and no draft
// waits. The profile keeps the approved text until a person approves the draft. A failure is tried
// again at the next run.
func (s *Service) refreshDescription(ctx context.Context, tid uuid.UUID, p Profile, offers []string, now time.Time) error {
	b := p.Bios[Long]
	if b == nil || b.Approved == nil || b.Draft != "" || now.Sub(b.Approved.At) < describeEvery {
		return nil
	}
	form := bioForm(p)
	form["offers"] = strings.Join(offers, "; ")
	if err := Draft(ctx, s.Writer, tid, p.Bios, []string{Long}, form); err != nil {
		return err
	}
	return saveBios(ctx, s.DB, tid, p.Bios)
}

// post writes and publishes this week's update.
func (s *Service) post(ctx context.Context, tid uuid.UUID, p Profile, offers []string, holidays []Holiday, now time.Time, c *counter) error {
	form := map[string]string{"business_name": p.Name.Value, "town": p.Address.Value}
	if len(offers) > 0 {
		// A different offer each week, in order.
		form["offer"] = offers[int(now.Unix()/int64(postEvery.Seconds()))%len(offers)]
	}
	first := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	c.add()
	if page, err := s.Google.Keywords(ctx, tid.String(), first.AddDate(0, -1, 0), first.AddDate(0, 0, -1), ""); err == nil {
		form["search_terms"] = topTerms(page.Keywords, searchTermsShown)
	}
	if len(holidays) > 0 && holidays[0].Date <= now.AddDate(0, 0, 10).Format(time.DateOnly) {
		form["holiday"] = holidays[0].Name + " on " + holidays[0].Date
	}
	out, err := s.Writer.Suggest(ctx, tid, "gbp_update", form)
	if err != nil {
		return fmt.Errorf("this week's update was not written: %w", err)
	}
	text := strings.TrimSpace(out.Text)
	if text == "" || utf8.RuneCountInString(text) > maxPostRunes {
		return errors.New("this week's update came back empty or too long")
	}
	in := gbp.PostInput{TopicType: "STANDARD", Summary: text}
	if p.Booking.URL != "" {
		in.CTA = &gbp.PostCTA{ActionType: "BOOK", URL: p.Booking.URL}
	} else if p.MainLink.URL != "" {
		in.CTA = &gbp.PostCTA{ActionType: "LEARN_MORE", URL: p.MainLink.URL}
	}
	c.add()
	// Sent once: a try that failed half way may have posted, and the next run reads the posts first.
	_, err = s.Google.CreatePost(ctx, tid.String(), in)
	return err
}

func topTerms(ks []gbp.Keyword, n int) string {
	ks = slices.Clone(ks)
	slices.SortStableFunc(ks, func(a, b gbp.Keyword) int { return int(b.Value - a.Value) })
	out := make([]string, 0, n)
	for _, k := range ks[:min(n, len(ks))] {
		out = append(out, k.Keyword)
	}
	return strings.Join(out, ", ")
}

// holidayViews says what each coming holiday shows: a date already on the profile or a person's
// choice.
func holidayViews(hs []Holiday, loc gbp.Location, choices map[string]string) []HolidayView {
	onGoogle := map[string]string{}
	for _, sp := range loc.SpecialHours.Periods {
		d := fmt.Sprintf("%04d-%02d-%02d", sp.StartDate.Year, sp.StartDate.Month, sp.StartDate.Day)
		onGoogle[d] = HolidayHours
		if sp.Closed {
			onGoogle[d] = HolidayClosed
		}
	}
	out := make([]HolidayView, 0, len(hs))
	for _, h := range hs {
		v := HolidayView{Holiday: h, Choice: onGoogle[h.Date]}
		if v.Choice == "" {
			v.Choice = choices[h.Date]
		}
		out = append(out, v)
	}
	return out
}

// currentChoices drops the dates that have passed.
func currentChoices(in map[string]string, now time.Time) map[string]string {
	out := map[string]string{}
	for d, v := range in {
		if d >= now.Format(time.DateOnly) {
			out[d] = v
		}
	}
	return out
}

// SetHoliday records a person's decision for a holiday and, unless the usual hours stand, sets the
// date's hours on the profile.
func (s *Service) SetHoliday(ctx context.Context, tid uuid.UUID, date, choice, open, closing string) (Optimisation, error) {
	if s.Google == nil {
		return Optimisation{}, ErrNoProfile
	}
	now := s.now().UTC()
	at, err := time.Parse(time.DateOnly, date)
	if err != nil || at.Before(now.Truncate(24*time.Hour)) || at.After(now.AddDate(0, 0, holidayDays)) {
		return Optimisation{}, ErrHoliday
	}
	day := gbp.SpecialDay{Date: date}
	switch choice {
	case HolidayUsual:
	case HolidayClosed:
		day.Closed = true
	case HolidayHours:
		if day.Open, day.Close = strings.TrimSpace(open), strings.TrimSpace(closing); day.Open == "" || day.Close == "" {
			return Optimisation{}, ErrHoliday
		}
	default:
		return Optimisation{}, ErrHoliday
	}
	if choice != HolidayUsual {
		if _, err := s.Google.UpdateLocation(ctx, tid.String(), gbp.LocationUpdate{SpecialHours: []gbp.SpecialDay{day}}); err != nil {
			return Optimisation{}, asProfileErr(err)
		}
	}
	t, err := s.DB.Tenant.Get(ctx, tid)
	if err != nil {
		return Optimisation{}, err
	}
	o, _ := ReadOptimisation(t)
	if o.Choices == nil {
		o.Choices = map[string]string{}
	}
	o.Choices[date] = choice
	if err := s.saveOptimisation(ctx, tid, o); err != nil {
		return Optimisation{}, err
	}
	return s.Optimise(ctx, tid, Allowed{})
}

type healthInput struct {
	photos                int
	photosRead, postsRead bool
	lastPost, now         time.Time
	holidays              []HolidayView
	newServices           []string
}

// health is Google's advice as a checklist worth 100 points. What could not be read is left out,
// so a failed read never looks like missing work.
func health(loc gbp.Location, in healthInput) []HealthItem {
	items := []HealthItem{
		{Key: "verified", Label: "Verified by Google", Points: 20, Done: loc.Metadata.HasVoiceOfMerchant,
			Advice: "Verify the profile in Google; until then customers may not see your changes."},
		{Key: "description", Label: "Description", Points: 10, Done: strings.TrimSpace(loc.Profile.Description) != "",
			Advice: "Approve the long bio on this page and push it to the profile."},
		{Key: "category", Label: "Main category", Points: 10, Done: loc.Categories.Primary.DisplayName != "",
			Advice: "Choose the category that says what the business is in Google Business Profile."},
		{Key: "phone", Label: "Phone number", Points: 10, Done: loc.PhoneNumbers.PrimaryPhone != "",
			Advice: "Add the business's phone in your account settings, then push it."},
		{Key: "website", Label: "Website", Points: 10, Done: loc.WebsiteURI != "",
			Advice: "Add a website, booking page or storefront, then push it."},
		{Key: "hours", Label: "Opening hours", Points: 10, Done: len(loc.RegularHours.Periods) > 0,
			Advice: "Set the opening hours in your account settings, then push them."},
		{Key: "services", Label: "Services", Points: 10, Done: len(loc.ServiceItems) > 0 && len(in.newServices) == 0,
			Advice: "Add the offers from your brand context as services."},
	}
	waiting := slices.ContainsFunc(in.holidays, func(h HolidayView) bool { return h.Choice == "" })
	if len(in.holidays) > 0 {
		items = append(items, HealthItem{Key: "holidays", Label: "Holiday hours", Points: 5, Done: !waiting,
			Advice: "Say whether you open on the coming holidays, so customers do not find a closed door."})
	}
	if in.photosRead {
		items = append(items, HealthItem{Key: "photos", Label: "Photos", Points: 10, Done: in.photos >= wantPhotos,
			Advice: fmt.Sprintf("Add at least %d photos of the outside, the inside and the work.", wantPhotos)})
	}
	if in.postsRead {
		items = append(items, HealthItem{Key: "posts", Label: "An update in the last week", Points: 5,
			Done: in.now.Sub(in.lastPost) < postEvery, Advice: "Post an update, or switch the weekly update on."})
	}
	for i := range items {
		if items[i].Done {
			items[i].Advice = ""
		}
	}
	return items
}

// score is the points done out of the points that applied.
func score(items []HealthItem) int {
	done, all := 0, 0
	for _, i := range items {
		all += i.Points
		if i.Done {
			done += i.Points
		}
	}
	if all == 0 {
		return 0
	}
	return (done*100 + all/2) / all
}
