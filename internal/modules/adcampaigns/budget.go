package adcampaigns

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	entsql "entgo.io/ent/dialect/sql"
	"entgo.io/ent/dialect/sql/sqljson"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/auditlog"
	"github.com/bengobox/marketflow-api/internal/ent/connectedaccount"
	"github.com/bengobox/marketflow-api/internal/ent/predicate"
	"github.com/bengobox/marketflow-api/internal/platform/adbudget"
	"github.com/bengobox/marketflow-api/internal/platform/adhealth"
	"github.com/bengobox/marketflow-api/internal/platform/runads"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
)

// Budget and end date of a running campaign (owner 2026-12-01, plan section O): the campaign
// page shows each running campaign's daily budget, total spend limit, spend so far and end date,
// and lets an admin change the limit, the end date and the daily budget where the platform keeps
// one. Lowering a budget or limit, or ending earlier, applies at once with Undo; anything that can
// raise spend (a higher budget or limit, removing the limit, a later end or no end) waits for an
// approving user's one tap on the campaign page or a WhatsApp reply, and never goes over the
// tenant's Run ads cap. Where the platform has no total limit (a Google daily budget, a Meta
// limit under the account's lowest spend_cap, TikTok in guided mode) MarketFlow holds it: the
// worker's budget guard pauses the campaign once the spend reaches it, with a notice. Every
// change is an ads.optimise audit row of kind budget, read back from the platform after writing.

// Who holds a limit or an end date.
const (
	ByPlatform   = "platform"
	ByMarketFlow = "marketflow"
)

// Budget modes.
const (
	ModeDaily = "daily" // a daily budget
	ModeTotal = "total" // a lifetime budget the platform holds
	ModeNone  = "none"  // no budget of its own (several ad sets or ad groups hold theirs)
)

// Record kinds (audit event ads.optimise, the optimiser's log).
const (
	KindBudget        = "budget"
	KindBudgetReached = "budget_reached"
	EventOptimise     = "ads.optimise"
)

// Record statuses, the optimiser's words.
const (
	RecApplied   = "applied"
	RecPending   = "pending"
	RecApplying  = "applying"
	RecUndone    = "undone"
	RecDismissed = "dismissed"
	RecFailed    = "failed"
)

// Service config keys (platform row, tenant row over it).
const (
	KeyBudgetTimeZone = "ads.budget.time_zone" // the time zone a MarketFlow end date ends in; default Africa/Nairobi
	KeyTikTokMode     = "run_ads.tiktok_mode"  // api once TikTok approves the app; guided otherwise
)

// Errors the handler maps.
var (
	ErrNotNow   = errors.New("this change cannot do that now")
	ErrNoBudget = errors.New("this campaign's budget cannot be read or changed from MarketFlow")
)

// BudgetError is a change the checks refused, with the reasons in plain words.
type BudgetError struct {
	Code     string   `json:"code"`
	Problems []string `json:"problems"`
}

func (e *BudgetError) Error() string { return strings.Join(e.Problems, " ") }

func refuse(code string, problems ...string) error {
	return &BudgetError{Code: code, Problems: problems}
}

// Abilities say which values can be changed from MarketFlow.
type Abilities struct {
	Daily bool `json:"daily"`
	Cap   bool `json:"cap"`
	End   bool `json:"end"`
	// RemoveCap is false when the limit is the platform's lifetime budget (it cannot be removed).
	RemoveCap bool `json:"remove_cap"`
}

// Budget is a running campaign's budget, total spend limit, spend and end date.
type Budget struct {
	Platform string `json:"platform"`
	Currency string `json:"currency"`
	Active   bool   `json:"active"`
	// Level is where the platform keeps the budget: campaign, ad_set or ad_group.
	Level string  `json:"level"`
	Mode  string  `json:"mode"`
	Daily float64 `json:"daily,omitempty"`
	// ChosenDaily is the owner's daily budget while MarketFlow keeps the lower Daily on the platform
	// near a total limit it holds (throttle.go); 0 when Daily is the owner's own.
	ChosenDaily float64 `json:"chosen_daily,omitempty"`
	// Total is a lifetime budget the platform holds (Google total budget, Meta or TikTok lifetime).
	Total float64 `json:"total,omitempty"`
	// PlatformCap is a spending limit the platform holds besides the budget (Meta spend_cap).
	PlatformCap float64 `json:"platform_cap,omitempty"`
	// MinPlatformCap is the platform's lowest spending limit (Meta, in the account currency).
	MinPlatformCap float64 `json:"min_platform_cap,omitempty"`
	// Cap is the total spend limit in force (0 for none) and CapBy who holds it.
	Cap   float64 `json:"cap,omitempty"`
	CapBy string  `json:"cap_by,omitempty"`
	Spent float64 `json:"spent"`
	// SpendKnown is false when the platform's spend could not be read (the guard then waits).
	SpendKnown bool `json:"spend_known"`
	// StartDate and EndDate are days (YYYY-MM-DD); EndBy says who holds the end; PlatformEnd is the
	// platform's own last day when MarketFlow holds an earlier one.
	StartDate   string `json:"start_date,omitempty"`
	EndDate     string `json:"end_date,omitempty"`
	EndBy       string `json:"end_by,omitempty"`
	PlatformEnd string `json:"platform_end,omitempty"`
	// CapReachedAt is when MarketFlow paused the campaign at its limit.
	CapReachedAt string    `json:"cap_reached_at,omitempty"`
	Can          Abilities `json:"can"`
	// Guided is true when the platform's budget is changed by the owner in its console (TikTok
	// before the app approval); Steps say how, ManageURL opens the exact page.
	Guided    bool     `json:"guided,omitempty"`
	Steps     []string `json:"steps,omitempty"`
	ManageURL string   `json:"manage_url,omitempty"`
	Notes     []string `json:"notes"`
	// MinDaily is the platform's lowest daily budget in Currency (adbudget, 0 when unknown).
	MinDaily float64 `json:"min_daily,omitempty"`
	// SpendFloor is how far above the spend a new budget or limit must be (1.1 is 10% above).
	SpendFloor float64 `json:"spend_floor"`
	// Today is the first day an end date may be, in TimeZone.
	Today    string `json:"today"`
	TimeZone string `json:"time_zone"`

	ref budgetRef
}

// budgetRef is what writing needs that the card does not show.
type budgetRef struct {
	object  string   // the budget's owner: Google budget resource, Meta campaign or ad set, TikTok campaign or ad group
	period  string   // Google DAILY or CUSTOM_PERIOD
	adsets  []string // Meta ad sets whose end time follows the end date
	lifeSet bool     // a Meta ad set with a lifetime budget (its end time cannot be cleared)
	offset  float64  // Meta smallest units per unit
	tz      string   // Meta "+0300" for end times
}

// BudgetChange is what the owner changes; nil leaves a value as it is.
type BudgetChange struct {
	Daily *float64 `json:"daily,omitempty"`
	// Cap is the total spend limit; 0 removes it.
	Cap *float64 `json:"cap,omitempty"`
	// EndDate is the last day (YYYY-MM-DD); "" removes the end date.
	EndDate *string `json:"end_date,omitempty"`
}

func (c BudgetChange) empty() bool { return c.Daily == nil && c.Cap == nil && c.EndDate == nil }

// Hold is what MarketFlow holds for one campaign: a limit the platform cannot keep and an end
// earlier than the platform's. Kept on the connected account (metadata key holdKey(ext)).
type Hold struct {
	Cap       float64 `json:"cap,omitempty"`
	Currency  string  `json:"currency,omitempty"`
	EndAt     string  `json:"end_at,omitempty"`   // RFC3339, the end of the last day in the hold's time zone
	EndDate   string  `json:"end_date,omitempty"` // YYYY-MM-DD
	SetBy     string  `json:"set_by,omitempty"`
	SetAt     string  `json:"set_at,omitempty"`
	ReachedAt string  `json:"reached_at,omitempty"` // the guard paused the campaign
	Failures  int     `json:"failures,omitempty"`
	NextAt    string  `json:"next_at,omitempty"` // the guard waits after failures
	LastError string  `json:"last_error,omitempty"`
	// Chosen is the owner's daily budget while the throttle (throttle.go) keeps Throttled on the
	// platform instead; Near makes the guard check the campaign on every tick.
	Chosen    float64 `json:"chosen_daily,omitempty"`
	Throttled float64 `json:"throttled_daily,omitempty"`
	Near      bool    `json:"near,omitempty"`
}

func (h Hold) empty() bool { return h.Cap <= 0 && h.EndAt == "" && h.Chosen <= 0 }

// HoldPrefix starts the connected account metadata key of a campaign's hold.
const HoldPrefix = "budget_hold:"

func holdKey(ext string) string { return HoldPrefix + ext }

func holdOf(acc *ent.ConnectedAccount, ext string) Hold {
	var h Hold
	if raw, ok := acc.Metadata[holdKey(ext)]; ok {
		b, _ := json.Marshal(raw)
		_ = json.Unmarshal(b, &h)
	}
	return h
}

// BudgetSource is a Source that reads and changes a campaign's budget.
type BudgetSource interface {
	ReadBudget(ctx context.Context, acc *ent.ConnectedAccount, externalID string) (Budget, error)
	// WriteBudget writes what the platform holds and returns the part MarketFlow must hold (a limit
	// or an end the platform cannot keep), with nil fields for what it wrote itself.
	WriteBudget(ctx context.Context, acc *ent.ConnectedAccount, externalID string, cur Budget, ch BudgetChange) (BudgetChange, error)
}

// BudgetView is the card: the budget and the recent budget changes (pending first).
type BudgetView struct {
	Budget  Budget      `json:"budget"`
	Changes []BudgetRec `json:"changes"`
	// RunAdsCap is the tenant's Run ads cap in the account currency (0 for none); a raise never
	// goes over it.
	RunAdsCap float64 `json:"run_ads_cap,omitempty"`
}

// BudgetRec is one budget change on the card (an ads.optimise row; the same JSON names as the
// optimiser's records, so Approve, Dismiss and Undo go through /ads-setup/optimise/{id}).
type BudgetRec struct {
	ID           string         `json:"id"`
	At           time.Time      `json:"at"`
	Platform     string         `json:"platform"`
	AccountID    string         `json:"connected_account_id"`
	CampaignID   string         `json:"campaign_id"`
	CampaignName string         `json:"campaign_name,omitempty"`
	Kind         string         `json:"kind"`
	Key          string         `json:"key"`
	Title        string         `json:"title"`
	Points       []string       `json:"points,omitempty"`
	Spend        bool           `json:"changes_spend"`
	Status       string         `json:"status"`
	Error        string         `json:"error,omitempty"`
	CanUndo      bool           `json:"can_undo"`
	By           string         `json:"by,omitempty"`
	Undo         map[string]any `json:"undo,omitempty"`
	// Change is what the record applies (pending) or applied; Prev what it replaced.
	Change *BudgetChange `json:"change,omitempty"`
	Prev   *BudgetChange `json:"prev,omitempty"`
	// RunAdsCap is the Run ads cap in the account currency when the change was asked for, used
	// when the exchange rate cannot be read at approval time.
	RunAdsCap float64 `json:"run_ads_cap,omitempty"`
	Currency  string  `json:"currency,omitempty"`
}

func (r BudgetRec) payload() map[string]any {
	b, _ := json.Marshal(r)
	var m map[string]any
	_ = json.Unmarshal(b, &m)
	delete(m, "id")
	delete(m, "can_undo")
	return m
}

func recOf(row *ent.AuditLog) BudgetRec {
	b, _ := json.Marshal(row.Payload)
	var r BudgetRec
	_ = json.Unmarshal(b, &r)
	r.ID, r.At = row.ID.String(), row.OccurredAt
	r.CanUndo = r.Status == RecApplied && r.Kind == KindBudget && r.Prev != nil
	return r
}

func payloadIs(field, value string) predicate.AuditLog {
	return func(s *entsql.Selector) {
		s.Where(sqljson.ValueEQ(auditlog.FieldPayload, value, sqljson.Path(field)))
	}
}

// BudgetDeps are what budget changes need besides the sources.
type BudgetDeps struct {
	// KESPer is treasury's rate (fxrate.Rates.KESPer); nil converts nothing.
	KESPer func(ctx context.Context, cur string) (float64, error)
	// Currency is the tenant's own currency (Run ads amounts without a currency are in it).
	Currency func(ctx context.Context, tid uuid.UUID) string
	// Notify tells the approving users about a change that waits for them (WhatsApp in their
	// window); Reached tells them MarketFlow paused a campaign at its limit or end.
	Notify  func(ctx context.Context, tid uuid.UUID, rec BudgetRec)
	Reached func(ctx context.Context, tid uuid.UUID, rec BudgetRec)
	// Moved tells the approving users MarketFlow moved budget between a run's platforms
	// (rebalance.go); AutoOK says whether the tenant's plan has the automatic optimiser (nil: yes).
	Moved  func(ctx context.Context, tid uuid.UUID, m Move)
	AutoOK func(ctx context.Context, tid uuid.UUID) bool
}

// WithBudget sets the budget dependencies.
func (s *Service) WithBudget(d BudgetDeps) *Service {
	s.budget = d
	return s
}

func (s *Service) rate() adbudget.Rate {
	if s.budget.KESPer == nil {
		return nil
	}
	return adbudget.RateFromKESPer(s.budget.KESPer)
}

// location is the time zone end dates and "today" are read in.
func (s *Service) location(ctx context.Context, tid uuid.UUID) (*time.Location, string) {
	name := strings.TrimSpace(svcconfig.Value(ctx, s.db, tid, KeyBudgetTimeZone))
	if name == "" {
		name = "Africa/Nairobi"
	}
	loc, err := time.LoadLocation(name)
	if err != nil {
		return time.UTC, "UTC"
	}
	return loc, name
}

func (s *Service) budgetSource(ctx context.Context, tid uuid.UUID, platform, accountID string) (*ent.ConnectedAccount, BudgetSource, error) {
	acc, src, err := s.account(ctx, tid, platform, accountID)
	if err != nil {
		return nil, nil, err
	}
	bs, ok := src.(BudgetSource)
	if !ok {
		return nil, nil, ErrNoBudget
	}
	return acc, bs, nil
}

// readBudget is the platform's read with what MarketFlow holds laid over it.
func (s *Service) readBudget(ctx context.Context, acc *ent.ConnectedAccount, bs BudgetSource, ext string) (Budget, error) {
	b, err := bs.ReadBudget(ctx, acc, ext)
	if err != nil {
		return Budget{}, err
	}
	if b.Notes == nil {
		b.Notes = []string{}
	}
	if b.Currency == "" {
		b.Currency, _ = acc.Metadata["currency"].(string)
	}
	b.Currency = strings.ToUpper(b.Currency)
	loc, name := s.location(ctx, acc.TenantID)
	b.Today, b.TimeZone = s.now().In(loc).Format(time.DateOnly), name
	h := holdOf(acc, ext)
	if h.Cap > 0 && (b.Cap <= 0 || h.Cap < b.Cap) {
		b.Cap, b.CapBy = h.Cap, ByMarketFlow
		b.CapReachedAt = h.ReachedAt
	}
	if h.Chosen > 0 && h.Throttled > 0 && math.Abs(b.Daily-h.Throttled) < 0.005 && math.Abs(h.Chosen-b.Daily) >= 0.005 {
		b.ChosenDaily = h.Chosen
		if h.ReachedAt != "" {
			b.Notes = append(b.Notes, fmt.Sprintf("MarketFlow paused this campaign near its total limit. Your daily budget of %s %s comes back when the limit is raised.", b.Currency, trimMoney(h.Chosen)))
		} else {
			b.Notes = append(b.Notes, fmt.Sprintf("%s may spend up to %s the daily budget, so MarketFlow sets %s %s a day until the limit is raised. Your daily budget of %s %s comes back then.",
				adbudget.Name(b.Platform), times(s.overdelivery(ctx, acc.TenantID)), b.Currency, trimMoney(b.Daily), b.Currency, trimMoney(h.Chosen)))
		}
	}
	if h.EndDate != "" && (b.EndDate == "" || h.EndDate < b.EndDate) {
		b.PlatformEnd = b.EndDate
		b.EndDate, b.EndBy = h.EndDate, ByMarketFlow
	}
	if b.EndDate != "" && b.EndBy == "" {
		b.EndBy = ByPlatform
	}
	if b.Cap > 0 && b.CapBy == "" {
		b.CapBy = ByPlatform
	}
	if b.SpendFloor == 0 {
		b.SpendFloor = 1
	}
	// The platform's lowest daily budget, the same check Run ads uses.
	if b.Mode == ModeDaily || b.Mode == ModeTotal {
		in := adbudget.Input{Platforms: []string{b.Platform}, Days: 1, Daily: map[string]float64{b.Platform: math.Max(b.Daily, 0.01)}, Currency: b.Currency,
			Floors: adbudget.Floors(ctx, s.db, acc.TenantID)}
		res := adbudget.Check(ctx, in, adbudget.MinimumsUSD(ctx, s.db, acc.TenantID), s.rate())
		if len(res.Platform) == 1 {
			b.MinDaily = res.Platform[0].MinDaily
		}
	}
	return b, nil
}

// GetBudget is the card for one campaign.
func (s *Service) GetBudget(ctx context.Context, tid uuid.UUID, platform, accountID, ext string) (*BudgetView, error) {
	acc, bs, err := s.budgetSource(ctx, tid, platform, accountID)
	if err != nil {
		return nil, err
	}
	b, err := s.readBudget(ctx, acc, bs, ext)
	if err != nil {
		return nil, err
	}
	v := &BudgetView{Budget: b, Changes: []BudgetRec{}}
	v.RunAdsCap, _ = s.runAdsCap(ctx, tid, b.Currency)
	rows, err := s.db.AuditLog.Query().Where(auditlog.TenantIDEQ(tid), auditlog.EventEQ(EventOptimise), auditlog.SubjectIDEQ(acc.ID),
		payloadIs("campaign_id", ext), auditlog.Or(payloadIs("kind", KindBudget), payloadIs("kind", KindBudgetReached), payloadIs("kind", KindBudgetThrottle))).
		Order(ent.Desc(auditlog.FieldOccurredAt)).Limit(10).All(ctx)
	if err == nil {
		for _, r := range rows {
			rec := recOf(r)
			rec.Undo = nil
			v.Changes = append(v.Changes, rec)
		}
	}
	return v, nil
}

// runAdsCap is the tenant's Run ads cap in cur (0 for none); ok is false when a cap is set but
// cannot be converted into cur.
func (s *Service) runAdsCap(ctx context.Context, tid uuid.UUID, cur string) (float64, bool) {
	t, err := s.db.Tenant.Get(ctx, tid)
	if err != nil {
		return 0, true
	}
	set, _ := runads.Load(ctx, s.db, t)
	amount, from := int64(0), ""
	switch {
	case set.TotalCapSet:
		amount, from = set.TotalCap, set.AmountsCurrency
		if from == "" && s.budget.Currency != nil {
			from = s.budget.Currency(ctx, tid)
		}
	case set.TotalCapKES > 0:
		amount, from = set.TotalCapKES, "KES"
	}
	if amount <= 0 {
		return 0, true
	}
	if from == "" {
		from = "KES"
	}
	if strings.EqualFold(from, cur) {
		return float64(amount), true
	}
	if r := s.rate(); r != nil {
		if k, ok := r(ctx, from, cur); ok {
			return math.Floor(float64(amount) * k), true // a limit converts down
		}
	}
	return 0, false
}

// ChangeResult is what a change did: Applied went through now, Pending waits for approval.
type ChangeResult struct {
	Budget  Budget     `json:"budget"`
	Applied *BudgetRec `json:"applied,omitempty"`
	Pending *BudgetRec `json:"pending,omitempty"`
}

// ChangeBudget checks a change, applies what lowers spend now and puts what raises it up for
// approval.
// name is the campaign's name as the page shows it, kept on the records.
func (s *Service) ChangeBudget(ctx context.Context, tid uuid.UUID, platform, accountID, ext, name string, ch BudgetChange, by string) (*ChangeResult, error) {
	if ch.empty() {
		return nil, refuse("nothing_to_change", "Change the daily budget, the total limit or the end date.")
	}
	acc, bs, err := s.budgetSource(ctx, tid, platform, accountID)
	if err != nil {
		return nil, err
	}
	cur, err := s.readBudget(ctx, acc, bs, ext)
	if err != nil {
		return nil, err
	}
	if err := s.check(cur, ch); err != nil {
		return nil, err
	}
	lower, raise := split(cur, ch)
	if lower.empty() && raise.empty() {
		return nil, refuse("nothing_to_change", "These are already the campaign's values.")
	}
	if len(name) > 200 {
		name = name[:200]
	}
	res := &ChangeResult{}
	var runCap float64
	if !raise.empty() {
		// The whole result of the raise must stay within the Run ads cap, checked before anything
		// is written so a refusal leaves the campaign as it was.
		capAmt, ok := s.runAdsCap(ctx, tid, cur.Currency)
		if !ok {
			return nil, refuse("rate_missing", "The exchange rate for your Run ads cap could not be read just now; try again shortly.")
		}
		if err := withinRunAdsCap(cur, merge(lower, raise), capAmt, s.location2(ctx, tid)); err != nil {
			return nil, err
		}
		runCap = capAmt
	}
	if !lower.empty() {
		rec, err := s.applyNow(ctx, acc, bs, ext, cur, lower, name, by)
		if err != nil {
			return nil, err
		}
		res.Applied = rec
		if cur, err = s.readBudget(ctx, s.reload(ctx, acc), bs, ext); err != nil {
			return nil, err
		}
	}
	if !raise.empty() {
		rec := BudgetRec{Platform: platform, AccountID: acc.ID.String(), CampaignID: ext, CampaignName: name, Kind: KindBudget,
			Key: KindBudget + ":" + ext + ":" + s.now().UTC().Format("20060102T150405.000"), Title: "Raise: " + describe(cur, raise),
			Points: points(cur, raise), Spend: true, Status: RecPending, By: by, Change: &raise, Prev: prevOf(cur, raise),
			RunAdsCap: runCap, Currency: cur.Currency}
		if p, _ := s.planThrottle(ctx, acc, ext, cur, raise); p.note() != "" {
			rec.Points = append(rec.Points, "Once approved: "+p.note())
		}
		row, err := s.db.AuditLog.Create().SetTenantID(tid).SetScope("tenant").SetEvent(EventOptimise).SetActor("marketflow-budget").
			SetSubjectType("connected_account").SetSubjectID(acc.ID).SetPayload(rec.payload()).Save(ctx)
		if err != nil {
			return nil, err
		}
		rec.ID, rec.At = row.ID.String(), row.OccurredAt
		res.Pending = &rec
		if s.budget.Notify != nil {
			s.budget.Notify(context.WithoutCancel(ctx), tid, rec)
		}
	}
	res.Budget = cur
	s.dropCache(ctx, acc)
	return res, nil
}

func (s *Service) location2(ctx context.Context, tid uuid.UUID) *time.Location {
	loc, _ := s.location(ctx, tid)
	return loc
}

func (s *Service) reload(ctx context.Context, acc *ent.ConnectedAccount) *ent.ConnectedAccount {
	if a, err := s.db.ConnectedAccount.Get(ctx, acc.ID); err == nil {
		return a
	}
	return acc
}

func (s *Service) dropCache(ctx context.Context, acc *ent.ConnectedAccount) {
	if s.cache == nil {
		return
	}
	keys := []string{}
	for _, d := range []int{7, 14, 30, 90} {
		keys = append(keys, cacheKey(acc.ID, d))
	}
	s.cache.Invalidate(ctx, keys...)
}

// check refuses values the platform or the owner's own limits would not allow.
func (s *Service) check(cur Budget, ch BudgetChange) error {
	var problems []string
	floor := cur.Spent * cur.SpendFloor
	money := func(v float64) string { return cur.Currency + " " + trimMoney(v) }
	if ch.Daily != nil {
		switch {
		case !cur.Can.Daily:
			problems = append(problems, "The daily budget of this campaign cannot be changed from MarketFlow.")
		case *ch.Daily <= 0 || math.IsNaN(*ch.Daily) || math.IsInf(*ch.Daily, 0):
			problems = append(problems, "Set a daily budget above zero.")
		case cur.MinDaily > 0 && *ch.Daily < cur.MinDaily:
			problems = append(problems, fmt.Sprintf("%s needs at least %s a day.", adbudget.Name(cur.Platform), money(cur.MinDaily)))
		}
	}
	if ch.Cap != nil {
		v := *ch.Cap
		switch {
		case !cur.Can.Cap:
			problems = append(problems, "The total limit of this campaign cannot be changed from MarketFlow.")
		case v < 0 || math.IsNaN(v) || math.IsInf(v, 0):
			problems = append(problems, "Set a total limit above zero, or remove it.")
		case v == 0 && !cur.Can.RemoveCap:
			problems = append(problems, "This campaign's lifetime budget is its limit and cannot be removed; lower or raise it instead.")
		case v > 0 && v <= floor:
			problems = append(problems, fmt.Sprintf("The campaign has spent %s, so the limit must be above %s.", money(cur.Spent), money(floor)))
		case v > 0 && cur.Mode == ModeTotal && cur.EndDate != "" && cur.MinDaily > 0:
			// A lifetime budget must still hold the platform's lowest daily budget for the days left.
			if left := daysLeft(cur.Today, endAfter(cur, ch)); left > 0 && (v-cur.Spent)/float64(left) < cur.MinDaily {
				problems = append(problems, fmt.Sprintf("%s needs at least %s a day; %s over the %d days left is too little.",
					adbudget.Name(cur.Platform), money(cur.MinDaily), money(v-cur.Spent), left))
			}
		}
	}
	if ch.EndDate != nil {
		d := strings.TrimSpace(*ch.EndDate)
		switch {
		case !cur.Can.End:
			problems = append(problems, "The end date of this campaign cannot be changed from MarketFlow.")
		case d == "":
			if limit := tiktokEnd(cur); cur.Platform == TikTok && limit != "" {
				problems = append(problems, "TikTok's own end date is "+limit+"; choose that day to go back to it, or remove it in TikTok Ads Manager.")
			} else if cur.Platform != TikTok && (cur.Mode == ModeTotal || cur.ref.lifeSet) {
				problems = append(problems, "A lifetime budget needs an end date, so it cannot be removed.")
			}
		default:
			if _, err := time.Parse(time.DateOnly, d); err != nil {
				problems = append(problems, "Choose the end date as a day.")
			} else if d < cur.Today {
				problems = append(problems, "The end date cannot be in the past; pause the campaign to stop it now.")
			} else if limit := tiktokEnd(cur); cur.Platform == TikTok && limit != "" && d > limit {
				problems = append(problems, "TikTok's own end date is "+limit+"; a later one is set in TikTok Ads Manager: open the ad group, Schedule, set the new end and save.")
			}
		}
	}
	if len(problems) > 0 {
		return refuse("invalid_budget", problems...)
	}
	return nil
}

// tiktokEnd is the ad group's own last day, which MarketFlow cannot move later (the update call
// replaces the whole ad group).
func tiktokEnd(cur Budget) string {
	if cur.PlatformEnd != "" {
		return cur.PlatformEnd
	}
	if cur.EndBy == ByPlatform {
		return cur.EndDate
	}
	return ""
}

// endAfter is the end date the change leaves.
func endAfter(cur Budget, ch BudgetChange) string {
	if ch.EndDate != nil {
		return strings.TrimSpace(*ch.EndDate)
	}
	return cur.EndDate
}

// daysLeft counts today and every day up to end (0 when there is no end).
func daysLeft(today, end string) int {
	t, err1 := time.Parse(time.DateOnly, today)
	e, err2 := time.Parse(time.DateOnly, end)
	if err1 != nil || err2 != nil || e.Before(t) {
		return 0
	}
	return int(e.Sub(t).Hours()/24) + 1
}

// split separates what lowers spend from what can raise it.
func split(cur Budget, ch BudgetChange) (lower, raise BudgetChange) {
	if ch.Daily != nil && math.Abs(*ch.Daily-dailyOf(cur)) >= 0.005 {
		if *ch.Daily > dailyOf(cur) {
			raise.Daily = ch.Daily
		} else {
			lower.Daily = ch.Daily
		}
	}
	if ch.Cap != nil && math.Abs(*ch.Cap-cur.Cap) >= 0.005 {
		switch {
		case *ch.Cap == 0: // removing the limit
			raise.Cap = ch.Cap
		case cur.Cap <= 0 || *ch.Cap < cur.Cap:
			lower.Cap = ch.Cap
		default:
			raise.Cap = ch.Cap
		}
	}
	if ch.EndDate != nil {
		d := strings.TrimSpace(*ch.EndDate)
		switch {
		case d == cur.EndDate:
		case d == "": // no end
			raise.EndDate = &d
		case cur.EndDate == "" || d < cur.EndDate:
			lower.EndDate = &d
		default:
			raise.EndDate = &d
		}
	}
	return lower, raise
}

func merge(a, b BudgetChange) BudgetChange {
	out := a
	if b.Daily != nil {
		out.Daily = b.Daily
	}
	if b.Cap != nil {
		out.Cap = b.Cap
	}
	if b.EndDate != nil {
		out.EndDate = b.EndDate
	}
	return out
}

// withinRunAdsCap refuses a raise that lets the campaign spend more than the Run ads cap in all:
// its total limit, or with no limit its daily budget over the days left. A campaign with neither
// a limit nor an end has no bound, so with a Run ads cap set it needs a limit first.
func withinRunAdsCap(cur Budget, ch BudgetChange, runCap float64, _ *time.Location) error {
	if runCap <= 0 {
		return nil
	}
	limit := cur.Cap
	if ch.Cap != nil {
		limit = *ch.Cap
	}
	daily := dailyOf(cur)
	if ch.Daily != nil {
		daily = *ch.Daily
	}
	end := endAfter(cur, ch)
	bound := math.Inf(1)
	if limit > 0 {
		bound = limit
	}
	if left := daysLeft(cur.Today, end); left > 0 && daily > 0 {
		bound = math.Min(bound, cur.Spent+daily*float64(left))
	}
	capText := cur.Currency + " " + trimMoney(runCap)
	if math.IsInf(bound, 1) {
		return refuse("over_run_ads_cap", "Your Run ads cap is "+capText+". Set a total limit or an end date at or under it before raising this campaign.")
	}
	if bound > runCap+0.005 {
		return refuse("over_run_ads_cap", fmt.Sprintf("This lets the campaign spend up to %s %s, over your Run ads cap of %s. Keep the total limit at %s or less, or raise the Run ads cap in Settings first.",
			cur.Currency, trimMoney(bound), capText, capText))
	}
	return nil
}

// prevOf is the current values of the fields a change touches (the Undo).
func prevOf(cur Budget, ch BudgetChange) *BudgetChange {
	p := BudgetChange{}
	if ch.Daily != nil {
		v := dailyOf(cur)
		p.Daily = &v
	}
	if ch.Cap != nil {
		v := cur.Cap
		p.Cap = &v
	}
	if ch.EndDate != nil {
		v := cur.EndDate
		p.EndDate = &v
	}
	return &p
}

func describe(cur Budget, ch BudgetChange) string {
	var parts []string
	m := func(v float64) string { return cur.Currency + " " + trimMoney(v) }
	if ch.Daily != nil {
		parts = append(parts, "daily budget "+m(*ch.Daily))
	}
	if ch.Cap != nil {
		if *ch.Cap == 0 {
			parts = append(parts, "no total limit")
		} else {
			parts = append(parts, "total limit "+m(*ch.Cap))
		}
	}
	if ch.EndDate != nil {
		if *ch.EndDate == "" {
			parts = append(parts, "no end date")
		} else {
			parts = append(parts, "ends "+*ch.EndDate)
		}
	}
	return strings.Join(parts, ", ")
}

func points(cur Budget, ch BudgetChange) []string {
	var out []string
	m := func(v float64) string {
		if v <= 0 {
			return "none"
		}
		return cur.Currency + " " + trimMoney(v)
	}
	day := func(d string) string {
		if d == "" {
			return "none"
		}
		return d
	}
	if ch.Daily != nil {
		out = append(out, "Daily budget "+m(dailyOf(cur))+" to "+m(*ch.Daily))
		learns := cur.Platform == Meta || cur.Platform == TikTok
		if n := adhealth.BudgetStepNote(platformName(cur.Platform), learns, dailyOf(cur), *ch.Daily); n != "" {
			out = append(out, n)
		}
	}
	if ch.Cap != nil {
		out = append(out, "Total limit "+m(cur.Cap)+" to "+m(*ch.Cap))
	}
	if ch.EndDate != nil {
		out = append(out, "End date "+day(cur.EndDate)+" to "+day(*ch.EndDate))
	}
	out = append(out, "Spent so far "+cur.Currency+" "+trimMoney(cur.Spent))
	return out
}

// applyNow writes a change, keeps what MarketFlow holds, reads it back and logs it with Undo.
func (s *Service) applyNow(ctx context.Context, acc *ent.ConnectedAccount, bs BudgetSource, ext string, cur Budget, ch BudgetChange, name, by string) (*BudgetRec, error) {
	rec := BudgetRec{Platform: cur.Platform, AccountID: acc.ID.String(), CampaignID: ext, CampaignName: name, Kind: KindBudget,
		Key: KindBudget + ":" + ext + ":" + s.now().UTC().Format("20060102T150405.000"), Title: "Lowered: " + describe(cur, ch),
		Points: points(cur, ch), Status: RecApplied, By: by, Change: &ch, Prev: prevOf(cur, ch), Currency: cur.Currency}
	p, err := s.write(ctx, acc, bs, ext, cur, ch, by)
	if err != nil {
		rec.Status, rec.Error = RecFailed, safeErr(err)
		s.logRec(ctx, acc, rec)
		return nil, err
	}
	if n := p.note(); n != "" {
		rec.Points = append(rec.Points, n)
	}
	saved := s.logRec(ctx, acc, rec)
	return &saved, nil
}

// write sends the change to the platform through the throttle (throttle.go), stores what
// MarketFlow holds and reads the result back. An empty change only applies the throttle (the
// guard). When the throttle pauses the campaign, the pause and its notice happen here too.
func (s *Service) write(ctx context.Context, acc *ent.ConnectedAccount, bs BudgetSource, ext string, cur Budget, ch BudgetChange, by string) (throttlePlan, error) {
	p, send := s.planThrottle(ctx, acc, ext, cur, ch)
	if send.empty() {
		if err := s.keepThrottle(ctx, acc, ext, p); err != nil {
			return p, err
		}
		if p.Pause {
			return p, s.pauseHeld(ctx, acc, ext, cur, "near", p)
		}
		return p, nil
	}
	held, err := bs.WriteBudget(ctx, acc, ext, cur, send)
	if err != nil {
		return p, err
	}
	p.Wrote = send.Daily != nil
	if err := s.writeHold(ctx, acc, ext, cur, ch, held, by); err != nil {
		return p, err
	}
	if err := s.keepThrottle(ctx, acc, ext, p); err != nil {
		return p, err
	}
	after, err := s.readBudget(ctx, s.reload(ctx, acc), bs, ext)
	if err != nil {
		return p, fmt.Errorf("the change was sent but could not be read back: %w", err)
	}
	if err := readBack(after, send); err != nil {
		return p, err
	}
	if p.Pause {
		return p, s.pauseHeld(ctx, acc, ext, after, "near", p)
	}
	return p, nil
}

// writeHold stores what MarketFlow holds after a write.
func (s *Service) writeHold(ctx context.Context, acc *ent.ConnectedAccount, ext string, cur Budget, ch, held BudgetChange, by string) error {
	if !held.empty() {
		if err := s.hold(ctx, acc, ext, cur, held, by); err != nil {
			return err
		}
	}
	// A limit or end the platform now keeps itself is no longer MarketFlow's to hold.
	if ch.Cap != nil && held.Cap == nil && holdOf(acc, ext).Cap > 0 {
		zero := 0.0
		if err := s.hold(ctx, acc, ext, cur, BudgetChange{Cap: &zero}, by); err != nil {
			return err
		}
	}
	return nil
}

// readBack checks the platform (and MarketFlow's hold) now show the change.
func readBack(after Budget, ch BudgetChange) error {
	near := func(a, b float64) bool { return math.Abs(a-b) <= math.Max(0.01, 0.005*b) }
	var off []string
	if ch.Daily != nil && !near(after.Daily, *ch.Daily) {
		off = append(off, fmt.Sprintf("daily budget %s (asked %s)", trimMoney(after.Daily), trimMoney(*ch.Daily)))
	}
	if ch.Cap != nil && !near(after.Cap, *ch.Cap) {
		off = append(off, fmt.Sprintf("total limit %s (asked %s)", trimMoney(after.Cap), trimMoney(*ch.Cap)))
	}
	if ch.EndDate != nil && after.EndDate != strings.TrimSpace(*ch.EndDate) {
		off = append(off, fmt.Sprintf("end date %q (asked %q)", after.EndDate, *ch.EndDate))
	}
	if len(off) > 0 {
		return fmt.Errorf("after the change the platform shows %s", strings.Join(off, ", "))
	}
	return nil
}

// hold stores (or clears) MarketFlow's limit and end for a campaign.
func (s *Service) hold(ctx context.Context, acc *ent.ConnectedAccount, ext string, cur Budget, ch BudgetChange, by string) error {
	h := holdOf(s.reload(ctx, acc), ext)
	if ch.Cap != nil {
		h.Cap, h.ReachedAt = *ch.Cap, ""
	}
	if ch.EndDate != nil {
		d := strings.TrimSpace(*ch.EndDate)
		h.EndDate, h.EndAt = d, ""
		if d != "" {
			day, err := time.ParseInLocation(time.DateOnly, d, s.location2(ctx, acc.TenantID))
			if err != nil {
				return err
			}
			h.EndAt = day.Add(24*time.Hour - time.Second).UTC().Format(time.RFC3339)
		}
		h.ReachedAt = ""
	}
	h.Currency, h.SetBy, h.SetAt, h.Failures, h.NextAt, h.LastError = cur.Currency, by, s.now().UTC().Format(time.RFC3339), 0, "", ""
	var val any = h
	if h.empty() {
		val = nil // JSON null: nothing held
	}
	return patchMetadata(ctx, s.db, acc.ID, map[string]any{holdKey(ext): val})
}

// patchMetadata merges top-level keys into a connected account's metadata in one statement.
func patchMetadata(ctx context.Context, db *ent.Client, id uuid.UUID, patch map[string]any) error {
	raw, err := json.Marshal(patch)
	if err != nil {
		return err
	}
	return db.ConnectedAccount.Update().Where(connectedaccount.IDEQ(id)).
		Modify(func(u *entsql.UpdateBuilder) {
			u.Set(connectedaccount.FieldMetadata, entsql.ExprFunc(func(b *entsql.Builder) {
				b.WriteString("(COALESCE(" + connectedaccount.FieldMetadata + ", '{}'::jsonb) || ")
				b.Arg(string(raw))
				b.WriteString("::jsonb)")
			}))
		}).Exec(ctx)
}

func (s *Service) logRec(ctx context.Context, acc *ent.ConnectedAccount, rec BudgetRec) BudgetRec {
	row, err := s.db.AuditLog.Create().SetTenantID(acc.TenantID).SetScope("tenant").SetEvent(EventOptimise).SetActor("marketflow-budget").
		SetSubjectType("connected_account").SetSubjectID(acc.ID).SetPayload(rec.payload()).Save(ctx)
	if err != nil {
		s.logger.Warn("budget change not logged", zap.String("campaign", rec.CampaignID), zap.Error(err))
		return rec
	}
	out := recOf(row)
	return out
}

// BudgetAction approves, dismisses or undoes a budget record (from the campaign page or a WhatsApp
// reply). Approving re-checks the change against the campaign as it is now and the Run ads cap.
func (s *Service) BudgetAction(ctx context.Context, tid, id uuid.UUID, action, by string) (BudgetRec, error) {
	row, err := s.db.AuditLog.Query().Where(auditlog.IDEQ(id), auditlog.TenantIDEQ(tid), auditlog.EventEQ(EventOptimise)).Only(ctx)
	if err != nil {
		return BudgetRec{}, ErrNoAccount
	}
	rec := recOf(row)
	if rec.Kind != KindBudget || row.SubjectID == nil {
		return rec, ErrNotNow
	}
	acc, bs, err := s.budgetSource(ctx, tid, rec.Platform, row.SubjectID.String())
	if err != nil {
		return rec, err
	}
	stamp := " on " + s.now().UTC().Format("2 Jan 2006 15:04") + " UTC"
	switch action {
	case "dismiss":
		if rec.Status != RecPending {
			return rec, ErrNotNow
		}
		rec.Status = RecDismissed
		rec.Points = append(rec.Points, "Dismissed by "+orMF(by)+stamp)
		return rec, s.claim(ctx, row, RecPending, rec)
	case "approve":
		if rec.Status != RecPending || rec.Change == nil {
			return rec, ErrNotNow
		}
		// One approval at a time: the record leaves pending before anything is sent.
		claimed := rec
		claimed.Status = RecApplying
		if err := s.claim(ctx, row, RecPending, claimed); err != nil {
			return rec, err
		}
		fail := func(err error) (BudgetRec, error) {
			rec.Status, rec.Error = RecPending, safeErr(err) // it can be approved again once fixed
			_, _ = row.Update().SetPayload(rec.payload()).Save(ctx)
			return rec, err
		}
		cur, err := s.readBudget(ctx, acc, bs, rec.CampaignID)
		if err != nil {
			return fail(err)
		}
		if err := s.check(cur, *rec.Change); err != nil {
			return fail(err)
		}
		capAmt, ok := s.runAdsCap(ctx, tid, cur.Currency)
		if !ok && strings.EqualFold(rec.Currency, cur.Currency) {
			capAmt, ok = rec.RunAdsCap, true // the cap as converted when the change was asked for
		}
		if !ok {
			return fail(refuse("rate_missing", "The exchange rate for your Run ads cap could not be read just now; try again shortly."))
		}
		if err := withinRunAdsCap(cur, *rec.Change, capAmt, nil); err != nil {
			return fail(err)
		}
		p, err := s.write(ctx, acc, bs, rec.CampaignID, cur, *rec.Change, by)
		if err != nil {
			return fail(err)
		}
		rec.Prev = prevOf(cur, *rec.Change)
		rec.Status, rec.Error = RecApplied, ""
		rec.Points = append(rec.Points, "Approved by "+orMF(by)+stamp)
		if n := p.note(); n != "" && !slices.Contains(rec.Points, "Once approved: "+n) {
			rec.Points = append(rec.Points, n)
		}
	case "undo":
		if rec.Status != RecApplied || rec.Prev == nil {
			return rec, ErrNotNow
		}
		cur, err := s.readBudget(ctx, acc, bs, rec.CampaignID)
		if err != nil {
			return rec, err
		}
		// Undo puts back values the campaign already had, so it needs no approval. A past end
		// date cannot come back; the campaign keeps today's.
		prev := *rec.Prev
		if prev.EndDate != nil && *prev.EndDate != "" && *prev.EndDate < cur.Today {
			t := cur.Today
			prev.EndDate = &t
		}
		if _, err := s.write(ctx, acc, bs, rec.CampaignID, cur, prev, by); err != nil {
			return rec, err
		}
		rec.Status = RecUndone
		rec.Points = append(rec.Points, "Undone by "+orMF(by)+stamp)
	default:
		return rec, ErrNotNow
	}
	if _, err := row.Update().SetPayload(rec.payload()).Save(ctx); err != nil {
		return rec, err
	}
	s.dropCache(ctx, acc)
	rec.CanUndo = rec.Status == RecApplied && rec.Prev != nil
	rec.Undo = nil
	return rec, nil
}

// claim moves a record from one status to the next only if it still has the first, so two
// approvals (a tap and a WhatsApp reply) never both write.
func (s *Service) claim(ctx context.Context, row *ent.AuditLog, from string, next BudgetRec) error {
	n, err := s.db.AuditLog.Update().Where(auditlog.IDEQ(row.ID), payloadIs("status", from)).SetPayload(next.payload()).Save(ctx)
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotNow
	}
	return nil
}

func orMF(by string) string {
	if by == "" {
		return "MarketFlow"
	}
	return by
}

func trimMoney(v float64) string {
	if v == math.Trunc(v) {
		return fmt.Sprintf("%.0f", v)
	}
	return fmt.Sprintf("%.2f", v)
}

// safeErr keeps a platform error short for the record.
func safeErr(err error) string {
	s := err.Error()
	if len(s) > 300 {
		s = s[:300]
	}
	return s
}
