package marketingos

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/tenant"
	"github.com/bengobox/marketflow-api/internal/modules/tenant/metastore"
)

// Plays turn the research into things to try (Find, Flip, Fix, Sprint 30). A play is one shape that
// keeps winning in the market (how the ad opens, why the buyer should care, the deal), the complaint
// buyers have elsewhere, our better version of it, what we expect and how it is measured. The
// writers get the best ones, each script says which play it follows (creative version
// metadata.play), and the results of those ads and posts decide whether the play is won or lost
// (plays_results.go). A won play leads the next ideas, a lost one is not tried again for a while.
//
// Everything is built in code from the scan's fixed labels and the complaint themes' fixed
// descriptions, so no competitor's words or name can reach a play.

// PlaysKey is the tenant metadata key: a list of Play.
const PlaysKey = "plays"

// Play statuses.
const (
	PlayProposed = "proposed" // the research found it, nothing was made with it yet
	PlayRunning  = "running"  // ads or posts follow it, no verdict yet
	PlayWon      = "won"
	PlayLost     = "lost"
	PlayRetired  = "retired" // turned off by the owner, or no longer seen in the market
)

const (
	maxOpenPlays   = 12
	maxClosedPlays = 20
	// playRest is how long a lost or retired play is left alone before the market may propose it
	// again.
	playRest = 90 * 24 * time.Hour
	// playUnseen retires a play nobody used when no competitor runs its shape any more.
	playUnseen = 60 * 24 * time.Hour
	// maxPlaySignals is how many plays the writers see.
	maxPlaySignals = 5
	// fixScore ranks a play built from a complaint alone below any shape that is proven to run.
	fixScore = 1
)

// Play is one thing to try.
type Play struct {
	// ID is the shape in words ("question.pain.discount", "fix.slow_service"), so the same finding
	// is the same play every week.
	ID        string `json:"id"`
	Format    string `json:"format,omitempty"`
	Hook      string `json:"hook,omitempty"`
	Angle     string `json:"angle,omitempty"`
	Offer     string `json:"offer,omitempty"`
	Complaint string `json:"complaint,omitempty"`

	Works      string `json:"works"`         // what works in the market
	Proof      string `json:"proof"`         // how we know
	Gap        string `json:"gap,omitempty"` // what buyers miss elsewhere
	Better     string `json:"better"`        // our version
	Hypothesis string `json:"hypothesis"`
	Measure    string `json:"measure"`

	Status string `json:"status"`
	Reason string `json:"reason,omitempty"` // why it was won, lost or retired
	// ByOwner marks a play the owner turned off: the research never brings it back.
	ByOwner bool    `json:"by_owner,omitempty"`
	Score   float64 `json:"score"`
	Uses    int     `json:"uses,omitempty"`    // approved videos and posters that follow it
	Results string  `json:"results,omitempty"` // their numbers in one line

	CreatedAt string `json:"created_at,omitempty"`
	SeenAt    string `json:"seen_at,omitempty"` // when the market last showed it
	StartedAt string `json:"started_at,omitempty"`
	ClosedAt  string `json:"closed_at,omitempty"`
}

// Open reports whether the play may still be used.
func (p Play) Open() bool { return p.Status != PlayLost && p.Status != PlayRetired }

// reopen puts a closed play back on the list as new: only work made from now on counts for it.
func (p *Play) reopen(stamp string) {
	p.Status, p.Reason, p.Results, p.ByOwner = PlayProposed, "", "", false
	p.Uses, p.StartedAt, p.ClosedAt, p.CreatedAt, p.SeenAt = 0, "", "", stamp, stamp
}

// playWords are a label's words in a play: what competitors do, and what we do.
type playWords struct{ they, we string }

// The labels are marketflow-ai's fixed lists (adintel/tags.go). "other" and "no_offer" say nothing,
// so they have no words here and count as unknown.
var (
	playHooks = map[string]playWords{
		"question":     {"open with a question to the viewer", "Open with a question your buyer already asks"},
		"bold_claim":   {"open with one bold statement", "Open with one bold statement you can prove"},
		"problem":      {"open by naming a problem", "Open by naming the problem your buyer has"},
		"result":       {"open with the result", "Open with what your buyer has at the end"},
		"offer_first":  {"open with the offer", "Open with what you offer"},
		"story":        {"open with a person in a scene", "Open with one real person in one real moment"},
		"social_proof": {"open with what customers say", "Open with what your own customers say"},
		"curiosity":    {"open with something unexpected", "Open with something your buyer does not expect"},
	}
	playAngles = map[string]playWords{
		"pain":         {"promise relief from a problem", "show how it takes that problem away"},
		"outcome":      {"sell the benefit", "show what gets better for the buyer"},
		"social_proof": {"show that others already use it", "show who already uses it"},
		"comparison":   {"compare it with the alternative", "compare it with what the buyer uses now"},
		"identity":     {"speak to one kind of person", "say clearly who it is for"},
		"urgency":      {"give a reason to act now", "give a true reason to act now"},
		"curiosity":    {"show something new", "show what is new about it"},
		"price_value":  {"sell value for money", "show what the buyer gets for the money"},
	}
	playOffers = map[string]playWords{
		"discount":      {"with a lower price", "name a saving only if you really give one"},
		"free_trial":    {"with a free trial", "let the buyer try it first if you can"},
		"bundle":        {"with a bundle", "offer two things that belong together"},
		"free_delivery": {"with free or fast delivery", "say how you deliver"},
		"guarantee":     {"with a guarantee", "say what you do when the buyer is not happy"},
		"limited_time":  {"until a date", "name the end date only if there is one"},
		"new_product":   {"for something new", "say what is new"},
	}
)

// ReadPlays reads the stored plays, best first: won, running, proposed, then the closed ones.
func ReadPlays(meta map[string]any) []Play {
	var out []Play
	raw, ok := meta[PlaysKey]
	if !ok {
		return nil
	}
	b, err := json.Marshal(raw)
	if err != nil || json.Unmarshal(b, &out) != nil {
		return nil
	}
	sortPlays(out)
	return out
}

var playRank = map[string]int{PlayWon: 0, PlayRunning: 1, PlayProposed: 2, PlayLost: 3, PlayRetired: 4}

func sortPlays(list []Play) {
	sort.SliceStable(list, func(i, j int) bool {
		a, b := list[i], list[j]
		if playRank[a.Status] != playRank[b.Status] {
			return playRank[a.Status] < playRank[b.Status]
		}
		if !a.Open() {
			return a.ClosedAt > b.ClosedAt
		}
		return a.Score > b.Score
	})
}

// BuildPlays brings the plays up to date with the research: new shapes are proposed, known ones get
// fresh proof, and an unused one nobody runs any more is retired. A play's own words and verdict stay.
func BuildPlays(prev []Play, meta map[string]any, now time.Time) []Play {
	stamp := now.UTC().Format(time.RFC3339)
	out := slices.Clone(prev)
	at := make(map[string]int, len(out))
	for i, p := range out {
		at[p.ID] = i
	}
	for _, f := range marketPlays(meta) {
		i, known := at[f.ID]
		if !known {
			f.Status, f.CreatedAt, f.SeenAt = PlayProposed, stamp, stamp
			out = append(out, f)
			continue
		}
		p := &out[i]
		p.SeenAt, p.Proof, p.Score = stamp, f.Proof, f.Score
		if p.Format == "" {
			p.Format = f.Format
		}
		if !p.Open() && !p.ByOwner && now.Sub(parseTime(p.ClosedAt)) >= playRest {
			// The market still pays for it and it rested long enough: one more try.
			p.reopen(stamp)
		}
	}
	for i := range out {
		if p := &out[i]; p.Status == PlayProposed && p.Uses == 0 && now.Sub(parseTime(p.SeenAt)) >= playUnseen {
			p.Status, p.Reason, p.ClosedAt = PlayRetired, "No competitor has run it for two months.", stamp
		}
	}
	return capPlays(out)
}

// capPlays sorts the plays and keeps the list small: the weakest proposals and the oldest closed
// plays go first.
func capPlays(list []Play) []Play {
	sortPlays(list)
	open, closed := 0, 0
	out := make([]Play, 0, len(list))
	for _, p := range list {
		if p.Open() {
			if open++; open > maxOpenPlays {
				continue
			}
		} else if closed++; closed > maxClosedPlays && !p.ByOwner {
			continue
		}
		out = append(out, p)
	}
	return out
}

// marketPlays are the plays the research shows now: one for each shape among the tagged winners,
// each answering one of the market's complaints, then one for each complaint no shape answers.
func marketPlays(meta map[string]any) []Play {
	type shape struct {
		play        Play
		formats     map[string]int
		competitors map[string]bool
		ads, days   int
		running     bool
	}
	found := map[string]*shape{}
	var order []string
	for _, w := range ReadScan(meta).Winners() {
		if w.Tags == nil {
			continue
		}
		p := Play{Hook: known(playHooks, w.Tags.HookType), Angle: known(playAngles, w.Tags.Angle), Offer: known(playOffers, w.Tags.OfferType)}
		if p.Hook == "" && p.Angle == "" {
			continue
		}
		p.ID = playID(p.Hook, p.Angle, p.Offer)
		s := found[p.ID]
		if s == nil {
			s = &shape{play: p, formats: map[string]int{}, competitors: map[string]bool{}}
			found[p.ID] = s
			order = append(order, p.ID)
		}
		s.ads++
		s.formats[w.Format]++
		s.competitors[strings.ToLower(w.Advertiser)] = true
		s.days = max(s.days, w.DaysShown)
		s.running = s.running || w.StillRunning
		s.play.Score += w.weight()
	}
	themes := playComplaints(meta)
	answered := map[string]bool{}
	var out []Play
	for i, id := range order {
		s := found[id]
		p := s.play
		p.Format = top(s.formats)
		p.Works = marketWords(p)
		p.Proof = proofLine(s.ads, len(s.competitors), s.days, s.running)
		var gap theme
		if len(themes) > 0 {
			gap = themes[i%len(themes)]
			answered[gap.key] = true
		}
		out = append(out, finishPlay(p, gap))
	}
	for _, t := range themes {
		if answered[t.key] {
			continue
		}
		p := Play{ID: "fix." + t.key, Score: fixScore, Proof: "It comes back in public reviews of similar businesses.",
			Works: "Buyers look for a business that does not have this problem."}
		out = append(out, finishPlay(p, t))
	}
	return out
}

// finishPlay writes our version, what we expect and how it is measured.
func finishPlay(p Play, gap theme) Play {
	var steps []string
	if w, ok := playHooks[p.Hook]; ok {
		steps = append(steps, w.we)
	}
	if w, ok := playAngles[p.Angle]; ok {
		steps = append(steps, w.we)
	}
	if w, ok := playOffers[p.Offer]; ok {
		steps = append(steps, w.we)
	}
	if gap.key != "" {
		p.Complaint = gap.key
		p.Gap = "Buyers of similar businesses complain about " + gap.words + "."
		steps = append(steps, "show how you do better on "+gap.words+", with something you really do")
	}
	p.Better = joinSteps(steps)
	p.Hypothesis = "This opening and reason bring more messages for the same money than our other ads."
	if p.Hook == "" && p.Angle == "" {
		p.Hypothesis = "Answering this complaint brings more messages for the same money than our other ads."
	}
	p.Measure = "Cost for each lead against our other ads. For posts: likes, comments and shares for each view."
	return p
}

func joinSteps(steps []string) string {
	if len(steps) == 0 {
		return ""
	}
	s := strings.Join(steps, ", then ")
	return strings.ToUpper(s[:1]) + s[1:] + "."
}

func marketWords(p Play) string {
	var parts []string
	for _, w := range []playWords{playHooks[p.Hook], playAngles[p.Angle]} {
		if w.they != "" {
			parts = append(parts, w.they)
		}
	}
	s := "Competitor ads that " + strings.Join(parts, " and ")
	if w, ok := playOffers[p.Offer]; ok {
		s += " " + w.they
	}
	return s + " keep running."
}

func proofLine(ads, competitors, days int, running bool) string {
	s := fmt.Sprintf("%s of %s, the longest ran %s", plural(ads, "ad"), plural(competitors, "competitor"), plural(days, "day"))
	if running {
		s += " and one is still running"
	}
	return s + "."
}

func plural(n int, word string) string {
	if n == 1 {
		return "1 " + word
	}
	return fmt.Sprintf("%d %ss", n, word)
}

func known(words map[string]playWords, label string) string {
	if _, ok := words[label]; ok {
		return label
	}
	return ""
}

func playID(parts ...string) string {
	var out []string
	for _, p := range parts {
		if p != "" {
			out = append(out, p)
		}
	}
	return strings.Join(out, ".")
}

type theme struct{ key, words string }

// playComplaints are the complaint report's top themes: fixed descriptions, never a reviewer's words.
func playComplaints(meta map[string]any) []theme {
	var out []theme
	for _, t := range complaintThemes(meta) {
		// The key becomes part of a play id, which has no spaces.
		out = append(out, theme{strings.ReplaceAll(t.Key, " ", "_"), t.Description})
	}
	return out
}

// PlaySignal is one play as the writers get it.
type PlaySignal struct {
	ID   string `json:"id"`
	Text string `json:"text"`
	// Won marks a play the business's own results proved.
	Won bool `json:"won,omitempty"`
}

// words is the play as a writer reads it.
func (p Play) words() string {
	if p.Format == "" {
		return p.Better
	}
	return "As a " + p.Format + ". " + p.Better
}

// playSignals are the plays to work with now: those that already won for this business first, then
// the running and proposed ones.
func playSignals(meta map[string]any) []PlaySignal {
	var out []PlaySignal
	for _, p := range ReadPlays(meta) {
		if !p.Open() || p.Better == "" {
			continue
		}
		text := p.words()
		if p.Status == PlayWon && p.Results != "" {
			text += " It worked for this business: " + p.Results
		}
		out = append(out, PlaySignal{ID: p.ID, Text: text, Won: p.Status == PlayWon})
		if len(out) == maxPlaySignals {
			break
		}
	}
	return out
}

// UpdatePlays changes a business's plays under a row lock, so the research, the results and the
// owner never overwrite each other. change returning the same plays writes nothing.
func UpdatePlays(ctx context.Context, db *ent.Client, tenantID uuid.UUID, change func(meta map[string]any, plays []Play) ([]Play, error)) error {
	tx, err := db.Tx(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }() // nothing left to roll back after a commit
	t, err := tx.Tenant.Query().Where(tenant.ID(tenantID), func(s *entsql.Selector) {
		if s.Dialect() == dialect.Postgres {
			s.ForUpdate()
		}
	}).Only(ctx)
	if err != nil {
		return err
	}
	before := ReadPlays(t.Metadata)
	after, err := change(t.Metadata, slices.Clone(before))
	if err != nil {
		return err
	}
	if slices.Equal(before, after) {
		return nil
	}
	if err := metastore.SetKeys(ctx, tx.Client(), tenantID, map[string]any{PlaysKey: after}); err != nil {
		return err
	}
	return tx.Commit()
}

// ErrPlayNotFound is a play id the business does not have.
var ErrPlayNotFound = errors.New("play not found")

// SetPlay is the owner's choice: off turns a play off for good, on puts a closed play back on the
// list.
func SetPlay(ctx context.Context, db *ent.Client, tenantID uuid.UUID, id string, on bool, now time.Time) error {
	return UpdatePlays(ctx, db, tenantID, func(_ map[string]any, plays []Play) ([]Play, error) {
		i := slices.IndexFunc(plays, func(p Play) bool { return p.ID == id })
		if i < 0 {
			return nil, ErrPlayNotFound
		}
		p, stamp := &plays[i], now.UTC().Format(time.RFC3339)
		switch {
		case !on && !p.ByOwner:
			p.Status, p.Reason, p.ByOwner, p.ClosedAt = PlayRetired, "You turned it off.", true, stamp
		case on && !p.Open():
			p.reopen(stamp)
		}
		return capPlays(plays), nil
	})
}
