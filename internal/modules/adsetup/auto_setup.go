package adsetup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	entsql "entgo.io/ent/dialect/sql"
	"entgo.io/ent/dialect/sql/sqljson"
	"github.com/google/uuid"
	"go.uber.org/zap"

	sharedcache "github.com/Bengo-Hub/cache"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/connectedaccount"
	"github.com/bengobox/marketflow-api/internal/integrations/google"
	"github.com/bengobox/marketflow-api/internal/integrations/meta"
	"github.com/bengobox/marketflow-api/internal/modules/googleads"
	"github.com/bengobox/marketflow-api/internal/platform/adaccounts"
	"github.com/bengobox/marketflow-api/internal/platform/metalock"
)

// Set-up that applies itself (owner, 2026-12-30: "ensure the improvements for each of the ads
// platforms are applied auto once the platforms are connected ... for the ones that need manual set
// show the steps and the exact external links"). The worker looks at every connected ad account within
// half a minute of its connection and once a day after that, and makes each fix marked Fix.Auto: they
// cost nothing, spend nothing and give nobody access. The checklist then shows what it did. A fix the
// owner took out again is not made a second time, and one a platform refuses waits longer each time.

// Keys on the connected account's metadata.
const (
	// setupNext is when the account is looked at next. A new sign-in drops it (integrations'
	// signInKeys), so a reconnected account is looked at straight away.
	setupNext = adaccounts.SetupNext
	metaSetup = "setup_auto"
)

const (
	setupTick     = 30 * time.Second
	setupAccounts = 10              // accounts of one look
	setupBudget   = 5 * time.Minute // one account
	setupLease    = 6 * time.Minute
	setupRounds   = 5                // a fix can open the next one: conversion, mapping, goals
	setupSoon     = 10 * time.Minute // the look after a change, once the platform shows it
	setupTries    = 5                // refusals of one fix before it is left to the owner
	setupLongest  = 7 * 24 * time.Hour
)

// States of an AutoNote.
const (
	AutoDone     = "done"     // MarketFlow made it
	AutoApplying = "applying" // it is being made now
	AutoRetry    = "retry"    // refused, and tried again later
	AutoManual   = "manual"   // left to the owner, with steps
	AutoNeeds    = "needs"    // waits for something only the owner has
	AutoDaily    = "daily"    // the daily check does it, campaign by campaign
)

// AutoNote is what MarketFlow did, is doing or needs for one check.
type AutoNote struct {
	State string `json:"state"`
	Text  string `json:"text"`
	At    string `json:"at,omitempty"`
	Next  string `json:"next,omitempty"`
	Link  *Link  `json:"link,omitempty"`
}

// setupMark is the last try of one fix.
type setupMark struct {
	Token string    `json:"token"` // the proposal it was made for
	At    time.Time `json:"at"`
	Done  bool      `json:"done,omitempty"`
	Owner bool      `json:"owner,omitempty"` // tapped by a person
	Tries int       `json:"tries,omitempty"`
	Next  time.Time `json:"next,omitempty"`
	Error string    `json:"error,omitempty"`
}

// setupState is an account's record of its fixes.
type setupState struct {
	Items map[string]setupMark `json:"items,omitempty"`
	// Fails counts the looks in a row that could not read the account.
	Fails int `json:"fails,omitempty"`
}

func setupOf(a *ent.ConnectedAccount) setupState {
	var st setupState
	if v, ok := a.Metadata[metaSetup]; ok {
		if b, err := json.Marshal(v); err == nil {
			_ = json.Unmarshal(b, &st)
		}
	}
	if st.Items == nil {
		st.Items = map[string]setupMark{}
	}
	return st
}

// connectedAt is when the account was last signed in, zero when not known.
func connectedAt(a *ent.ConnectedAccount) time.Time {
	s, _ := a.Metadata["connected_at"].(string)
	t, _ := time.Parse(time.RFC3339, s)
	return t
}

// due reports whether the item's fix is one to make now.
func (st setupState) due(it Item, now, connected time.Time) bool {
	if it.Fix == nil || !it.Fix.Auto || it.Fix.run == nil {
		return false
	}
	m, tried := st.Items[it.Key]
	switch {
	case !tried || m.Token != it.Fix.Token:
		return true
	case m.Done:
		return false // made once: open again means somebody took it out
	case m.At.Before(connected):
		return true // refused under the old sign-in
	}
	return m.Tries < setupTries && !now.Before(m.Next)
}

// mark records a try.
func (st setupState) mark(it Item, now time.Time, owner bool, err error) {
	m := setupMark{Token: it.Fix.Token, At: now.UTC(), Done: err == nil, Owner: owner}
	if err != nil {
		if old := st.Items[it.Key]; old.Token == m.Token {
			m.Tries = old.Tries
		}
		m.Error = clip(refusal(err), 300)
		first, longest := 24*time.Hour, setupLongest
		if passing(err) {
			first, longest = 30*time.Minute, 24*time.Hour
		}
		m.Next = now.UTC().Add(doubled(first, m.Tries, longest))
		m.Tries++
	}
	st.Items[it.Key] = m
}

// doubled is first after no earlier failure, twice as long after each one, never over longest.
func doubled(first time.Duration, failures int, longest time.Duration) time.Duration {
	d := first
	for ; failures > 0 && d < longest; failures-- {
		d *= 2
	}
	return min(d, longest)
}

// passing reports a failure that says nothing about the fix: no answer, a server fault, a rate limit.
func passing(err error) bool {
	var ge *google.AdsError
	var me *meta.GraphError
	var bad *InputError
	switch {
	case errors.As(err, &ge):
		return ge.Status >= 500 || ge.Status == http.StatusTooManyRequests
	case errors.As(err, &me):
		return meta.Transient(err)
	case errors.As(err, &bad):
		return false
	}
	return !refusedByTikTok(err)
}

// proposed are the values the fix proposes, and missing the labels of those only the owner knows.
func proposed(fields []Field) (in map[string]string, missing []string) {
	in = map[string]string{}
	for _, f := range fields {
		in[f.Key] = f.Value
		if f.Required && strings.TrimSpace(f.Value) == "" {
			missing = append(missing, f.Label)
		}
	}
	return in, missing
}

// heldByLock reports a fix that waits for Facebook's lock: it changes the ad account itself.
func heldByLock(key string, a *ent.ConnectedAccount, now time.Time) bool {
	if key != "meta.pixel" {
		return false
	}
	at, locked := metalock.Since(a, now)
	return locked && !lockTestedAt(a).After(at)
}

// ApplySetup makes the account's open fixes and answers how many it made and when to look again. The
// caller holds the account (hold).
func (h *Handler) ApplySetup(ctx context.Context, id uuid.UUID) (made int, wait time.Duration, err error) {
	for round := 0; ; round++ {
		a, err := h.DB.ConnectedAccount.Get(ctx, id)
		if err != nil {
			return made, time.Hour, err
		}
		cfg := LoadConfig(ctx, h.DB, a.TenantID)
		if !cfg.AutoFix {
			return made, cfg.AutoEvery, nil
		}
		st := setupOf(a)
		list, err := h.check(ctx, a.TenantID, a, cfg)
		if err != nil {
			var stop *errStop
			if errors.As(err, &stop) {
				return made, 24 * time.Hour, nil // it needs a new sign-in, which starts this again
			}
			st.Fails++
			return made, doubled(15*time.Minute, st.Fails-1, 24*time.Hour), errors.Join(err, h.keepSetup(ctx, id, st))
		}
		if st.Fails > 0 {
			st.Fails = 0
			if err := h.keepSetup(ctx, id, st); err != nil {
				return made, setupSoon, err
			}
		}
		ran := 0
		for _, it := range list.Items {
			now := time.Now()
			if round >= setupRounds-1 || ctx.Err() != nil || !st.due(it, now, connectedAt(a)) || heldByLock(it.Key, a, now) {
				continue
			}
			in, missing := proposed(it.Fix.Fields)
			if len(missing) > 0 {
				continue
			}
			v, ferr := cleanInput(it.Fix.Fields, in)
			if ferr == nil {
				ferr = it.Fix.run(ctx, v)
			}
			if a.AccountType == typeMeta && meta.NeedsPerson(ferr) {
				// It says nothing about this fix, which waits for the lock (heldByLock).
				if err := metalock.Set(ctx, h.DB, a.ID); err != nil {
					return made, setupSoon, err
				}
				continue
			}
			st.mark(it, now, false, ferr)
			h.record(ctx, a.TenantID, a, fixRequest{Item: it.Key, Input: in}, true, ferr)
			if err := h.keepSetup(ctx, id, st); err != nil {
				return made, setupSoon, err
			}
			if ferr == nil {
				ran++
				made++
			}
		}
		if ran == 0 {
			return made, st.wait(list.Items, made, cfg.AutoEvery), ctx.Err()
		}
	}
}

// wait is how long the account is left alone: a short while after a change, else until the first
// refused fix may be tried again, at the latest the usual interval.
func (st setupState) wait(items []Item, made int, every time.Duration) time.Duration {
	if made > 0 {
		return setupSoon
	}
	for _, it := range items {
		m, ok := st.Items[it.Key]
		if ok && it.Fix != nil && it.Fix.Auto && m.Token == it.Fix.Token && !m.Done && m.Tries < setupTries {
			every = min(every, max(time.Until(m.Next), setupSoon))
		}
	}
	return every
}

func (h *Handler) keepSetup(ctx context.Context, id uuid.UUID, st setupState) error {
	return googleads.PatchMetadata(context.WithoutCancel(ctx), h.DB, id, map[string]any{metaSetup: st})
}

func (h *Handler) lookAgain(ctx context.Context, id uuid.UUID, at time.Time) error {
	return googleads.PatchMetadata(context.WithoutCancel(ctx), h.DB, id, map[string]any{setupNext: at.UTC().Format(time.RFC3339)})
}

// hold takes a business's accounts of one kind for a change, over all replicas: two of them share
// settings (where Meta's events go). It waits up to patience for whoever has them. held is false when
// that was not long enough, and err says that nothing is known because Redis did not answer.
func (h *Handler) hold(ctx context.Context, a *ent.ConnectedAccount, patience time.Duration) (release func(), held bool, err error) {
	if h.Lock == nil {
		return func() {}, true, nil
	}
	key := "marketflow:ads-setup:" + a.TenantID.String() + ":" + a.AccountType
	until := time.Now().Add(patience)
	for {
		release, held, err = h.Lock(ctx, key, setupLease)
		if held || err != nil || !time.Now().Before(until) {
			if release == nil {
				release = func() {}
			}
			return release, held, err
		}
		select {
		case <-ctx.Done():
			return func() {}, false, ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}

// RunSetup is the worker's loop.
func (h *Handler) RunSetup(ctx context.Context) {
	t := time.NewTicker(setupTick)
	defer t.Stop()
	for {
		h.setupDue(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// setupTurn is the accounts whose turn it is, the new ones first.
func (h *Handler) setupTurn(now time.Time) *ent.ConnectedAccountQuery {
	next := sqljson.Path(setupNext)
	return h.DB.ConnectedAccount.Query().
		Where(connectedaccount.AccountTypeIn(typeGoogle, typeMeta, typeTikTok), connectedaccount.StatusEQ("active"), func(s *entsql.Selector) {
			s.Where(entsql.Or(entsql.Not(sqljson.HasKey(connectedaccount.FieldMetadata, next)), entsql.IsNull(connectedaccount.FieldMetadata),
				sqljson.ValueLTE(connectedaccount.FieldMetadata, now.UTC().Format(time.RFC3339), next)))
		}).
		Order(func(s *entsql.Selector) { s.OrderExpr(entsql.Expr("metadata->>'" + setupNext + "' ASC NULLS FIRST")) }).
		Limit(setupAccounts)
}

func (h *Handler) setupDue(ctx context.Context) {
	rows, err := h.setupTurn(time.Now()).All(ctx)
	if err != nil {
		h.Logger.Warn("ads set-up: accounts", zap.Error(err))
		return
	}
	for _, a := range rows {
		if ctx.Err() != nil {
			return
		}
		h.setupOne(ctx, a)
	}
}

// setupOne looks at one account. Its next turn is written first, so an account that breaks the look
// does not come up again at once and hold back the others.
func (h *Handler) setupOne(ctx context.Context, a *ent.ConnectedAccount) {
	defer sharedcache.Recover(h.Logger, "ads-auto-setup", zap.String("account", a.ID.String()))
	release, held, err := h.hold(ctx, a, 0)
	if !held || err != nil {
		return // another replica or the owner is at it
	}
	defer release()
	if err := h.lookAgain(ctx, a.ID, time.Now().Add(time.Hour)); err != nil {
		h.Logger.Warn("ads set-up: next look not kept", zap.String("account", a.ID.String()), zap.Error(err))
		return
	}
	wait := 24 * time.Hour
	if t, err := h.DB.Tenant.Get(ctx, a.TenantID); err == nil && !adaccounts.Read(t.Metadata).Hidden(adaccounts.PlatformOf(a.AccountType), a.ExternalID) {
		ctx, cancel := context.WithTimeout(ctx, setupBudget)
		defer cancel()
		made, held := 0, h.lookAtLock(ctx, a, LoadConfig(ctx, h.DB, a.TenantID).LockDays)
		if made, wait, err = h.ApplySetup(ctx, a.ID); err != nil {
			h.Logger.Warn("ads set-up: account not finished", zap.String("account", a.ID.String()), zap.String("error", safeErr(err)))
		}
		if held {
			wait = min(wait, 24*time.Hour) // whatever the interval of the set-up
		}
		if made > 0 {
			h.Logger.Info("ads set-up: applied", zap.String("account", a.ID.String()), zap.Int("fixes", made))
		}
	}
	if err := h.lookAgain(ctx, a.ID, time.Now().Add(wait)); err != nil {
		h.Logger.Warn("ads set-up: next look not kept", zap.String("account", a.ID.String()), zap.Error(err))
	}
}

// setupNow lets the worker look at the tenant's accounts at its next tick: automatic set-up was just
// switched on.
func (h *Handler) setupNow(ctx context.Context, tid uuid.UUID) error {
	ids, err := h.DB.ConnectedAccount.Query().Where(connectedaccount.TenantIDEQ(tid),
		connectedaccount.AccountTypeIn(typeGoogle, typeMeta, typeTikTok), connectedaccount.StatusEQ("active")).IDs(ctx)
	for _, id := range ids {
		err = errors.Join(err, h.lookAgain(ctx, id, time.Now()))
	}
	return err
}

// day is how a date reads in the texts below, in the reader's own words rather than a stamp. The day
// is Nairobi's: in UTC, work done after midnight would carry the date of the day before.
func day(t time.Time) string { return t.In(nairobi).Format("2 January 2006") }

var nairobi = time.FixedZone("EAT", 3*60*60)

// shown is the checklist as the page gets it: a copy with what MarketFlow did, is doing or needs for
// each check, and with the points the owner ticked. The second answer says that a fix waits for the
// worker.
func (h *Handler) shown(list Checklist, a *ent.ConnectedAccount, cfg Config, slug string) (Checklist, bool) {
	st, now, connected, ticked := setupOf(a), time.Now(), connectedAt(a), confirmed(a)
	list.Items = slices.Clone(list.Items)
	list.AutoFix, list.Applying = cfg.AutoFix, false
	for i := range list.Items {
		it := &list.Items[i]
		if at, ok := ticked[it.Key]; ok && it.Confirm && it.Status == StatusInfo {
			it.Status, it.ConfirmedAt = StatusOK, at
		}
		if n := h.noteOf(*it, st, a, cfg, slug, now, connected); n != nil {
			it.Auto = n
		}
		if it.Auto == nil {
			continue
		}
		switch it.Auto.State {
		case AutoApplying:
			list.Applying = true
		case AutoRetry, AutoManual:
			byHand(it, cfg, a.ExternalID)
		}
	}
	return list, list.Applying
}

func (h *Handler) noteOf(it Item, st setupState, a *ent.ConnectedAccount, cfg Config, slug string, now, connected time.Time) *AutoNote {
	m, tried := st.Items[it.Key]
	if it.Status == StatusOK && tried && m.Done && !m.Owner {
		return &AutoNote{State: AutoDone, Text: "MarketFlow did this for you on " + day(m.At) + ".", At: m.At.Format(time.RFC3339)}
	}
	if !cfg.AutoFix || it.Fix == nil || !it.Fix.Auto {
		return nil
	}
	if _, missing := proposed(it.Fix.Fields); len(missing) > 0 {
		return &AutoNote{State: AutoNeeds, Text: "MarketFlow does this by itself as soon as it has: " + strings.ToLower(strings.Join(missing, ", ")) + ". Add it to your business profile, or type it here.",
			Link: &Link{Label: "Open your profile", URL: "/" + slug + "/settings/profile"}}
	}
	switch {
	case heldByLock(it.Key, a, now):
		return &AutoNote{State: AutoNeeds, Text: "MarketFlow does this by itself once Facebook takes changes on this account again. See the first point."}
	case st.due(it, now, connected):
		return &AutoNote{State: AutoApplying, Text: "MarketFlow is setting this up now. It takes a minute or two."}
	case m.Done && now.Sub(m.At) < setupSoon:
		return &AutoNote{State: AutoApplying, Text: "MarketFlow has done this. " + platformName(a) + " shows it in a few minutes.", At: m.At.Format(time.RFC3339)}
	case m.Done:
		return &AutoNote{State: AutoManual, Text: "This was set up on " + day(m.At) + " and has been taken out since, so MarketFlow leaves it as it is. Use the button to put it back.", At: m.At.Format(time.RFC3339)}
	}
	n := &AutoNote{State: AutoRetry, At: m.At.Format(time.RFC3339), Next: m.Next.Format(time.RFC3339),
		Text: fmt.Sprintf("MarketFlow tried this on %s, and it was refused: %s It tries again by itself on %s.", day(m.At), sentence(m.Error), day(m.Next))}
	if m.Tries >= setupTries {
		n.State, n.Next = AutoManual, ""
		n.Text = fmt.Sprintf("MarketFlow tried this %d times, last on %s, and it was refused: %s Do it with the steps below, or press the button to try once more.", m.Tries, day(m.At), sentence(m.Error))
	}
	return n
}

func platformName(a *ent.ConnectedAccount) string {
	return map[string]string{typeGoogle: "Google", typeMeta: "Meta", typeTikTok: "TikTok"}[a.AccountType]
}

// sentence ends a provider's words with one full stop.
func sentence(s string) string {
	if s = strings.TrimSpace(s); s != "" && !strings.ContainsAny(s[len(s)-1:], ".!?") {
		s += "."
	}
	return s
}

// byHand adds the steps and the page for doing a fix on the platform itself, once MarketFlow could not.
func byHand(it *Item, cfg Config, id string) {
	key, _, _ := strings.Cut(it.Key, ":")
	how, ok := handSteps[key]
	if !ok {
		return
	}
	if len(it.Steps) == 0 {
		it.Steps = how.steps
	}
	if it.Link == nil {
		if _, page, found := strings.Cut(it.Key, ":"); found {
			id = page
		}
		it.Link = cfg.link(how.link, how.label, id)
	}
}
