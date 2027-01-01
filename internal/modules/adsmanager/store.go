package adsmanager

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	entsql "entgo.io/ent/dialect/sql"
	sharedcache "github.com/Bengo-Hub/cache"
	"github.com/bengobox/marketflow-api/internal/encryption"
	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/campaign"
	"github.com/bengobox/marketflow-api/internal/ent/connectedaccount"
	"github.com/bengobox/marketflow-api/internal/integrations/meta"
	"github.com/bengobox/marketflow-api/internal/modules/adinterests"
	"github.com/bengobox/marketflow-api/internal/modules/brandimages"
	"github.com/bengobox/marketflow-api/internal/platform/adtier"
	"github.com/bengobox/marketflow-api/internal/platform/metalock"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
	"github.com/google/uuid"
	"go.uber.org/zap"
)

// Campaign statuses a boost moves through (Campaign.status).
const (
	// CampaignPending is a boost saved before its launch credits are charged; the launch worker
	// ignores it. It becomes launching once paid, or is deleted when the charge is refused.
	CampaignPending   = "pending"
	CampaignLaunching = "launching"
	CampaignActive    = "active"
	CampaignFailed    = "failed"
	CampaignPaused    = "paused"
)

// stored is Campaign.metadata.launch: the confirmed plan (no token) and the progress.
type stored struct {
	Plan  storedPlan `json:"plan"`
	State State      `json:"state"`
	// Round grows each time the launch starts again for another goal (change_goal.go), so a save the
	// worker had begun for the old goal is not written over the new one.
	Round int `json:"round,omitempty"`
}

type storedPlan struct {
	AdAccountConnID string         `json:"ad_account_connected_id"`
	PageConnID      string         `json:"page_connected_id"`
	InstagramID     string         `json:"instagram_user_id,omitempty"`
	Currency        string         `json:"currency"`
	Budget          int64          `json:"budget"`
	Start           time.Time      `json:"start"`
	End             time.Time      `json:"end"` // the zero time for a daily boost that runs until paused
	Objective       string         `json:"objective"`
	WhatsAppNumber  string         `json:"whatsapp_number,omitempty"`
	Countries       []string       `json:"countries"`
	Cities          []meta.GeoCity `json:"cities,omitempty"`
	AgeMin          int            `json:"age_min,omitempty"`
	AgeMax          int            `json:"age_max,omitempty"`
	AssetID         string         `json:"asset_id"`
	ExtraAssetIDs   []string       `json:"extra_asset_ids,omitempty"`
	Message         string         `json:"message"`
	Headline        string         `json:"headline,omitempty"`
	Description     string         `json:"description,omitempty"`
	Link            string         `json:"link,omitempty"`
	Welcome         string         `json:"welcome,omitempty"`
	PrivacyURL      string         `json:"privacy_url,omitempty"` // leads: shown on the instant form
	LaunchCharged   bool           `json:"launch_charged,omitempty"`
	// BudgetMode, DailyBudget and Days: see Plan. A plan stored before them is a total boost.
	BudgetMode  string `json:"budget_mode,omitempty"`
	DailyBudget int64  `json:"daily_budget,omitempty"`
	Days        int    `json:"days,omitempty"`
	// Dynamic: the owner asked for one dynamic creative ad (Test my hooks and videos).
	Dynamic bool `json:"dynamic,omitempty"`
	// Interests are the ones the owner kept in the Boost dialog: null means the launch finds them
	// (adinterests), an empty list that the owner wants none.
	Interests []meta.Interest `json:"interests"`
	// Replaced are Meta campaigns of an earlier goal that Meta did not remove; they are paused there.
	Replaced []string `json:"replaced_campaigns,omitempty"`
}

// Worker runs due launches. One pod per period (ClaimPeriod), at most Batch launches a tick.
type Worker struct {
	DB     *ent.Client
	Keys   *encryption.KeyProvider
	Meta   *meta.Client
	Logger *zap.Logger
	Every  time.Duration
	Batch  int
	Now    func() time.Time
	// Gate reads the plan's ad optimisations (adtier); nil allows all.
	Gate *adtier.Gate
	// Interests finds the audience's starting interests for a boost that names none; nil sends none.
	Interests *adinterests.Finder
	// OnFailed hears of a launch that stopped, so the owner is told; nil tells nobody.
	OnFailed func(ctx context.Context, f FailedLaunch)
}

// FailedLaunch is a boost that stopped while launching.
type FailedLaunch struct {
	TenantID, CampaignID uuid.UUID
	Name, Reason         string
	At                   time.Time
	CanRetry             bool
	Remedy               *Remedy
}

// Meta automation switches (tenant row over the platform row, on unless "off").
const (
	KeyMetaCreative = "ads.meta.advantage_creative"
	KeyMetaAudience = "ads.meta.advantage_audience"
)

// metaAutomation is the Advantage+ creative features and audience of a tenant's new Meta ads: on
// by default on a plan with the automatic improvements, off when the business turned them off or
// the plan lacks them (owner, 2026-12-01: Starter posts organically only).
func metaAutomation(ctx context.Context, db *ent.Client, g *adtier.Gate, tid uuid.UUID) (features []string, audience *bool) {
	plan := g.Has(ctx, tid, adtier.AutoOptimise)
	off := func(k string) bool {
		return strings.EqualFold(strings.TrimSpace(svcconfig.Value(ctx, db, tid, k)), "off")
	}
	if !plan || off(KeyMetaCreative) {
		features = []string{}
	}
	aud := plan && !off(KeyMetaAudience)
	return features, &aud
}

func NewWorker(db *ent.Client, keys *encryption.KeyProvider, m *meta.Client, logger *zap.Logger) *Worker {
	return &Worker{DB: db, Keys: keys, Meta: m, Logger: logger.Named("ads-launch"), Every: 30 * time.Second, Batch: 20, Now: time.Now}
}

func (w *Worker) Run(ctx context.Context) {
	t := time.NewTicker(w.Every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if sharedcache.ClaimPeriod(ctx, "marketflow:ads-launch", w.Every) {
				w.Tick(ctx)
			}
		}
	}
}

// Tick steps every launching campaign whose next_at has come, through the partial
// campaigns_launching index.
func (w *Worker) Tick(ctx context.Context) {
	rows, err := w.DB.Campaign.Query().
		// The literal predicate of the campaigns_launching index (a bind parameter would stop
		// Postgres from using the partial index).
		Where(func(s *entsql.Selector) {
			s.Where(entsql.ExprP("status = 'launching'"))
			s.Where(entsql.ExprP("COALESCE((" + s.C(campaign.FieldMetadata) + "->'launch'->'state'->>'next_at')::timestamptz, 'epoch') <= now()"))
		}).
		Order(ent.Asc(campaign.FieldUpdatedAt)).
		Limit(w.Batch).
		All(ctx)
	if err != nil {
		w.Logger.Error("load launches", zap.Error(err))
		return
	}
	for _, c := range rows {
		if err := w.step(ctx, c); err != nil {
			w.Logger.Warn("launch step", zap.String("campaign", c.ID.String()), zap.Error(err))
		}
	}
}

func (w *Worker) step(ctx context.Context, c *ent.Campaign) error {
	var l stored
	if b, err := json.Marshal(c.Metadata["launch"]); err == nil {
		_ = json.Unmarshal(b, &l)
	}
	plan, err := w.plan(ctx, c, l.Plan)
	if err != nil {
		// The step it stopped at is kept, so Try again works once the account is connected again.
		l.State.FailedAt, l.State.Stage, l.State.Error = cmp.Or(l.State.Stage, StageCampaign), StageFailed, err.Error()
		if err := w.save(ctx, c.ID, l, CampaignFailed); err != nil {
			return err
		}
		w.failed(ctx, c, l.State)
		return nil
	}
	actID := plan.AdAccountID
	var seen *FundingSeen
	funded := func(ctx context.Context) (bool, error) {
		a, err := w.Meta.AdAccountHealth(ctx, plan.Token, actID)
		if err != nil {
			return false, err
		}
		days := plan.Days
		if days <= 0 {
			days = int(plan.End.Sub(plan.Start).Hours()/24) + 1
		}
		q := BuildQuote(a, plan.Budget, days, 0)
		seen = seenFrom(q, w.Now())
		return q.Ready(l.State.PaidOK), nil
	}
	save := func(ctx context.Context, st State) error {
		// What this step read on Meta rides along, so the Add funds step shows a live figure.
		if seen != nil {
			st.FundingSeen = seen
		}
		l.State = st
		status := CampaignLaunching
		switch st.Stage {
		case StageLive:
			status = CampaignActive
		case StageFailed:
			status = CampaignFailed
		}
		return w.save(ctx, c.ID, l, status)
	}
	before, hadAd, hadSet := l.State.Attempts, l.State.AdID != "", l.State.AdSetID != ""
	st, err := Step(ctx, w.Meta, plan, l.State, w.Now().UTC(), funded, save)
	w.noteLock(ctx, l.Plan.AdAccountConnID, hadAd, st)
	w.noteWhatsApp(ctx, l.Plan, hadSet, st)
	switch {
	case err != nil:
		return err
	case st.Stage == StageFailed:
		w.failed(ctx, c, st)
	case st.Error != "" && st.Attempts != before:
		// Meta's answer to every failed try is kept: a launch that gives up shows only its last one.
		w.Logger.Warn("launch step to be tried again", zap.String("campaign", c.ID.String()), zap.String("stage", st.Stage),
			zap.Int("attempts", st.Attempts), zap.String("error", st.Error))
	}
	return nil
}

// noteLock keeps what this step showed about Facebook's lock on the ad account: it stopped on it, or
// Meta made the ad. A campaign or an ad set proves nothing: on 2026-12-30 Meta took both and refused
// only the ad.
func (w *Worker) noteLock(ctx context.Context, account string, hadAd bool, st State) {
	id, err := uuid.Parse(account)
	if err != nil {
		return
	}
	switch {
	case st.Stage == StageFailed && strings.HasPrefix(st.Error, needsOwner):
		err = metalock.Set(ctx, w.DB, id)
	case !hadAd && st.AdID != "":
		err = metalock.Clear(ctx, w.DB, id)
	}
	if err != nil {
		w.Logger.Warn("Facebook's lock not kept", zap.String("account", account), zap.Error(err))
	}
}

// noteWhatsApp keeps on the Page whether Meta took an ad of it that opens WhatsApp: the next Boost form
// then starts with a goal that can run (startGoal).
func (w *Worker) noteWhatsApp(ctx context.Context, p storedPlan, hadSet bool, st State) {
	id, err := uuid.Parse(p.PageConnID)
	if err != nil || !opensWhatsApp(p.Objective) {
		return
	}
	switch {
	case st.Stage == StageFailed && whatsAppMissing(st.Error):
		err = metalock.SetNoWhatsApp(ctx, w.DB, id)
	case !hadSet && st.AdSetID != "":
		err = metalock.ClearNoWhatsApp(ctx, w.DB, id)
	}
	if err != nil {
		w.Logger.Warn("the Page's WhatsApp link not kept", zap.String("page", p.PageConnID), zap.Error(err))
	}
}

// failed logs a launch that stopped and tells the owner (OnFailed).
func (w *Worker) failed(ctx context.Context, c *ent.Campaign, st State) {
	w.Logger.Warn("launch failed", zap.String("campaign", c.ID.String()), zap.String("stage", st.FailedAt), zap.String("error", st.Error))
	if w.OnFailed != nil {
		w.OnFailed(ctx, FailedLaunch{TenantID: c.TenantID, CampaignID: c.ID, Name: c.Name, Reason: st.Error,
			At: w.Now().UTC(), CanRetry: retryable(CampaignFailed, st) == nil, Remedy: remedyAt(c, st)})
	}
}

// videoGone stops a launch whose video was deleted.
const videoGone = "the video for this boost no longer exists"

// plan rebuilds the launch plan with fresh tokens and the asset's current URL.
func (w *Worker) plan(ctx context.Context, c *ent.Campaign, sp storedPlan) (Plan, error) {
	adTok, actID, err := w.token(ctx, c.TenantID, sp.AdAccountConnID, "meta_ad_account")
	if err != nil {
		return Plan{}, fmt.Errorf("the ad account is no longer connected; reconnect it")
	}
	pageTok, pageID, err := w.token(ctx, c.TenantID, sp.PageConnID, "facebook_page")
	if err != nil {
		return Plan{}, fmt.Errorf("the Facebook Page is no longer connected; reconnect it")
	}
	assetID, _ := uuid.Parse(sp.AssetID)
	asset, err := w.DB.CreativeAsset.Get(ctx, assetID)
	if err != nil || asset.TenantID != c.TenantID || asset.PurgedAt != nil {
		return Plan{}, errors.New(videoGone)
	}
	if err := brandimages.CheckUse(ctx, w.DB, c.TenantID, asset.VersionID); errors.Is(err, brandimages.ErrFaceUse) {
		return Plan{}, err
	}
	features, audience := metaAutomation(ctx, w.DB, w.Gate, c.TenantID)
	// Dynamic creative is read afresh before the ad set exists: a switch turned off or a pixel
	// removed since the boost was confirmed makes it an ordinary boost with extras. Once the ad
	// set is dynamic, State.Dynamic keeps it so (Step).
	var dyn struct {
		on           bool
		pixel, event string
		hooks        []string
	}
	if sp.Dynamic {
		dyn.pixel = TenantPixel(ctx, w.DB, c.TenantID)
		dyn.on = DynamicSwitchOn(ctx, w.DB, c.TenantID) && dyn.pixel != ""
		dyn.event = DynamicEvent(ctx, w.DB, c.TenantID)
		if v, err := w.DB.CreativeVersion.Get(ctx, asset.VersionID); err == nil && v.TenantID == c.TenantID {
			dyn.hooks = VersionHooks(v)
		}
	}
	interests := sp.Interests
	if interests == nil && w.Interests != nil && audience != nil && *audience && (c.MetaAdsetID == nil || *c.MetaAdsetID == "") {
		if v, err := w.DB.CreativeVersion.Get(ctx, asset.VersionID); err == nil && v.TenantID == c.TenantID {
			interests = w.Interests.For(ctx, v, adTok)
		}
	}
	return Plan{Name: c.Name, AdAccountID: actID, Token: adTok, Currency: sp.Currency, Budget: sp.Budget, Interests: interests,
		Dynamic: dyn.on, AssetID: sp.AssetID, Hooks: dyn.hooks, PixelID: dyn.pixel, PixelEvent: dyn.event,
		BudgetMode: sp.BudgetMode, DailyBudget: sp.DailyBudget, Days: sp.Days, Start: sp.Start, End: sp.End, Objective: sp.Objective, PageID: pageID, InstagramID: sp.InstagramID,
		WhatsAppNumber: sp.WhatsAppNumber, Countries: sp.Countries, Cities: sp.Cities, AgeMin: sp.AgeMin, AgeMax: sp.AgeMax,
		VideoURL: asset.URL, Message: sp.Message, Headline: sp.Headline, Description: sp.Description, Link: sp.Link, Welcome: sp.Welcome,
		PageToken: pageTok, PrivacyURL: sp.PrivacyURL, Extras: w.extraVariants(ctx, c.TenantID, sp.ExtraAssetIDs),
		CreativeFeatures: features, AdvantageAudience: audience}, nil
}

func (w *Worker) token(ctx context.Context, tid uuid.UUID, connID, accountType string) (token, externalID string, err error) {
	id, err := uuid.Parse(connID)
	if err != nil {
		return "", "", err
	}
	a, err := w.DB.ConnectedAccount.Query().
		Where(connectedaccount.IDEQ(id), connectedaccount.TenantIDEQ(tid), connectedaccount.AccountTypeEQ(accountType), connectedaccount.StatusEQ("active")).
		Only(ctx)
	if err != nil {
		return "", "", err
	}
	if w.Keys == nil || a.TokenCiphertext == "" {
		return "", "", errors.New("no token")
	}
	tok, err := w.Keys.Decrypt(ctx, a.TokenCiphertext)
	return tok, a.ExternalID, err
}

// save writes the launch into metadata (jsonb ||, other keys kept) and mirrors the Meta ids into
// the Campaign columns the insights job already reads.
func (w *Worker) save(ctx context.Context, id uuid.UUID, l stored, status string) error {
	return SaveLaunch(ctx, w.DB, id, l, status)
}

// SaveLaunch is shared by the worker and the API (confirm paid, pause).
func SaveLaunch(ctx context.Context, db *ent.Client, id uuid.UUID, l stored, status string) error {
	b, err := json.Marshal(map[string]any{"launch": l})
	if err != nil {
		return err
	}
	// The owner's "I have paid" (markPaid) may arrive while the worker is between its read and this
	// write: once stored it stays.
	paid := "COALESCE((" + campaign.FieldMetadata + "->'launch'->'state'->>'paid_confirmed')::boolean, false)"
	value := entsql.ExprFunc(func(bd *entsql.Builder) {
		bd.WriteString("(COALESCE(" + campaign.FieldMetadata + ", '{}'::jsonb) || CASE WHEN " + paid + " THEN jsonb_set(")
		bd.Arg(string(b))
		bd.WriteString("::jsonb, '{launch,state,paid_confirmed}', 'true'::jsonb) ELSE ")
		bd.Arg(string(b))
		bd.WriteString("::jsonb END)")
	})
	u := db.Campaign.Update().
		// A paused or cancelled boost is never moved back by a worker save.
		Where(campaign.IDEQ(id), campaign.StatusIn(CampaignLaunching, CampaignActive), inRound(l.Round)).
		SetStatus(status).
		Modify(func(ub *entsql.UpdateBuilder) { ub.Set(campaign.FieldMetadata, value) })
	if l.State.CampaignID != "" {
		u.SetMetaCampaignID(l.State.CampaignID)
	}
	if l.State.AdSetID != "" {
		u.SetMetaAdsetID(l.State.AdSetID)
	}
	if l.State.AdID != "" {
		u.SetMetaAdID(l.State.AdID)
	}
	_, err = u.Save(ctx)
	return err
}

// markPaid keeps the owner's "I have paid" on a launching boost and nothing else, so it cannot undo a
// step the worker is saving at the same moment. A launch waiting for the money is looked at right away.
func markPaid(ctx context.Context, db *ent.Client, id uuid.UUID, now time.Time) error {
	state := campaign.FieldMetadata + "->'launch'->'state'"
	value := entsql.ExprFunc(func(bd *entsql.Builder) {
		bd.WriteString("jsonb_set(" + campaign.FieldMetadata + ", '{launch,state}', (" + state + ") || jsonb_build_object('paid_confirmed', true) || " +
			"CASE WHEN " + state + "->>'stage' = '" + StageFunding + "' THEN jsonb_build_object('next_at', ")
		bd.Arg(now.UTC().Format(time.RFC3339Nano))
		bd.WriteString("::text) ELSE '{}'::jsonb END)")
	})
	return db.Campaign.Update().Where(campaign.IDEQ(id), campaign.StatusEQ(CampaignLaunching)).
		Modify(func(ub *entsql.UpdateBuilder) { ub.Set(campaign.FieldMetadata, value) }).Exec(ctx)
}

// extraVariants loads a boost's extra videos; one removed since the boost was made is skipped,
// so the main ad still runs.
func (w *Worker) extraVariants(ctx context.Context, tid uuid.UUID, ids []string) []Variant {
	var out []Variant
	for _, raw := range ids {
		id, err := uuid.Parse(raw)
		if err != nil {
			continue
		}
		a, err := w.DB.CreativeAsset.Get(ctx, id)
		if err != nil || a.TenantID != tid || a.PurgedAt != nil {
			continue
		}
		if brandimages.CheckUse(ctx, w.DB, tid, a.VersionID) != nil {
			continue
		}
		out = append(out, Variant{AssetID: a.ID.String(), VideoURL: a.URL})
	}
	return out
}
