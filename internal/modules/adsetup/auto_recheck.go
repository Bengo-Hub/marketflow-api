package adsetup

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/auditlog"
	"github.com/bengobox/marketflow-api/internal/integrations/google"
	"github.com/bengobox/marketflow-api/internal/modules/googleads"
)

// Owner re-checks (owner, 2026-12-01). The scheduled run keeps its 7-day wait after a refusal, so
// the job cannot loop. When the owner presses Check now, Try again on a record, or approves a
// lead-ready run, MarketFlow re-reads Google and tries each refused change once more: a fix made
// in Google Ads since (lead form terms accepted, a group paused) shows at once. Applied, undone and
// dismissed changes are never touched, nothing that changes spend is applied, and each press is
// one bounded pass (rate-limited per account or per record).

// ChangeResolved is a refused change or a manual step that is no longer needed (done in Google Ads).
const ChangeResolved = "resolved"

type ownerRetryKey struct{}

// WithOwnerRetry marks a run the owner started: refused changes are tried again now.
func WithOwnerRetry(ctx context.Context) context.Context {
	return context.WithValue(ctx, ownerRetryKey{}, true)
}

func ownerRetry(ctx context.Context) bool {
	v, _ := ctx.Value(ownerRetryKey{}).(bool)
	return v
}

// issueKey is what one card on the campaign page stands for: variants of the same change (an
// exclusion token that changed, a lead page tried with another page) fold into one record. Changes
// that are different issues keep their own key (each Google recommendation, each asset kind, each
// automation change).
func issueKey(c Change) string {
	switch c.Kind {
	case KindExclusions, KindConversions:
		return c.Kind
	case KindLeadForm:
		return c.Kind + ":" + c.CampaignID
	case KindLeadPage:
		return c.Kind + ":" + c.CampaignID + ":" + groupOf(c)
	}
	if c.Key == "" {
		return "id:" + c.ID
	}
	return c.Key
}

// resolve marks the newest refused or manual record of a key as no longer needed.
func (o *AutoOptimiser) resolve(ctx context.Context, a *ent.ConnectedAccount, key, why string) {
	c, row := o.lastChange(ctx, a, key)
	if row == nil || !retried(c.Status) {
		return
	}
	o.settle(ctx, row, c, ChangeResolved, why)
}

// lastChange is the newest record of a change on the account; the row is nil when there is none.
func (o *AutoOptimiser) lastChange(ctx context.Context, a *ent.ConnectedAccount, key string) (Change, *ent.AuditLog) {
	row, err := o.H.DB.AuditLog.Query().
		Where(auditlog.TenantIDEQ(a.TenantID), auditlog.EventEQ(EventOptimise), auditlog.SubjectIDEQ(a.ID), payloadIs("key", key)).
		Order(ent.Desc(auditlog.FieldOccurredAt)).First(ctx)
	if err != nil {
		return Change{}, nil
	}
	return changeOf(row), row
}

// settle moves a record to a new status, keeping its last state as an attempt.
func (o *AutoOptimiser) settle(ctx context.Context, row *ent.AuditLog, c Change, status, why string) {
	now := o.now().UTC()
	c.Attempts = foldAttempt(c.Attempts, Attempt{At: c.when(), Status: c.Status, Error: c.Error})
	c.Status, c.Error, c.Steps, c.LastAt = status, "", nil, &now
	c.Points = append(c.Points, why)
	if _, err := row.Update().SetPayload(c.payload()).Save(ctx); err != nil {
		o.Logger.Warn("auto-optimiser: record not updated")
	}
}

// openRows are the account's records that still need something: refused or manual (newest first).
func (o *AutoOptimiser) openRows(ctx context.Context, a *ent.ConnectedAccount) []*ent.AuditLog {
	rows, err := o.H.DB.AuditLog.Query().
		Where(auditlog.TenantIDEQ(a.TenantID), auditlog.EventEQ(EventOptimise), auditlog.SubjectIDEQ(a.ID)).
		Order(ent.Desc(auditlog.FieldOccurredAt)).Limit(300).All(ctx)
	if err != nil {
		return nil
	}
	seen := map[string]bool{}
	var out []*ent.AuditLog
	for _, r := range rows {
		c := changeOf(r)
		k := issueKey(c)
		if seen[k] {
			continue // only the newest row of an issue is its record
		}
		seen[k] = true
		if retried(c.Status) || (c.Status == ChangeFailed && businessProfileRefusal(c.Error)) {
			out = append(out, r)
		}
	}
	return out
}

// recheckProfile re-reads an asset group that sent its clicks to the Business Profile: once it has
// a Final URL of its own, or it is paused or removed (the owner made a new group), the step is done.
func (o *AutoOptimiser) recheckProfile(ctx context.Context, ads google.Ads, a *ent.ConnectedAccount, row *ent.AuditLog) {
	c := changeOf(row)
	gid := groupOf(c)
	if c.Kind != KindLeadPage || gid == "" || !digitsOnly(c.CampaignID) || c.Undo["new_group"] != nil {
		return
	}
	groups, err := ads.CampaignGroups(ctx, a.ExternalID, c.CampaignID)
	if err != nil {
		o.note(ctx, row, c, "Checked again; Google did not answer: "+safeErr(err))
		return
	}
	for _, g := range groups {
		if g.ID != gid {
			continue
		}
		state, _, _ := strings.Cut(g.Status, "/")
		switch {
		case len(g.FinalURLs) > 0:
			o.settle(ctx, row, c, ChangeResolved, "Fixed in Google Ads: the asset group now opens "+g.FinalURLs[0])
		case state == "PAUSED" || state == "REMOVED":
			o.settle(ctx, row, c, ChangeResolved, "Fixed in Google Ads: the old asset group is "+strings.ToLower(state))
		default:
			o.note(ctx, row, c, "Checked again; the asset group still sends its clicks to the Business Profile")
		}
		return
	}
	o.settle(ctx, row, c, ChangeResolved, "Fixed in Google Ads: the old asset group is gone")
}

// note records a re-check that changed nothing, as an attempt on the record.
func (o *AutoOptimiser) note(ctx context.Context, row *ent.AuditLog, c Change, what string) {
	now := o.now().UTC()
	c.Attempts = foldAttempt(c.Attempts, Attempt{At: now, Status: "checked", Error: what})
	c.LastAt = &now
	if _, err := row.Update().SetPayload(c.payload()).Save(ctx); err != nil {
		o.Logger.Warn("auto-optimiser: re-check not kept")
	}
}

// metaLastCheck is the account metadata key of the owner's last Check now.
const metaLastCheck = "auto_optimise_checked_at"

// CheckNow is the owner's Check now: the free fixes with every refused change tried once more, the
// Business Profile steps re-read, and a note on each open record the pass did not change.
func (o *AutoOptimiser) CheckNow(ctx context.Context, a *ent.ConnectedAccount) error {
	if a.AccountType == typeMeta || a.AccountType == typeYouTube {
		err := o.RunAccount(ctx, a) // meta_auto.go, youtube_audit.go
		_ = googleads.PatchMetadata(ctx, o.H.DB, a.ID, map[string]any{metaLastCheck: o.now().UTC().Format(time.RFC3339)})
		return err
	}
	ads, err := o.H.googleAds(ctx, a)
	if err != nil {
		return err
	}
	return o.checkNow(ctx, ads, a)
}

func (o *AutoOptimiser) checkNow(ctx context.Context, ads google.Ads, a *ent.ConnectedAccount) error {
	ctx = WithOwnerRetry(ctx)
	before := snapshot(o.openRows(ctx, a))
	runErr := o.runGoogle(ctx, ads, a)
	o.closeOpen(ctx, ads, a, before)
	_ = googleads.PatchMetadata(ctx, o.H.DB, a.ID, map[string]any{metaLastCheck: o.now().UTC().Format(time.RFC3339)})
	return runErr
}

// closeOpen re-reads the Business Profile steps and notes a check on every open record the pass
// left as it was, so the owner sees when it was last looked at and what was found.
func (o *AutoOptimiser) closeOpen(ctx context.Context, ads google.Ads, a *ent.ConnectedAccount, before map[string]string) {
	paused := map[string]bool{} // by campaign id, read once each
	for _, r := range o.openRows(ctx, a) {
		c := changeOf(r)
		if was, ok := before[r.ID.String()]; !ok || was != payloadJSON(r) {
			continue // this pass tried it: its record already says what Google answered
		}
		if c.Kind == KindLeadPage && (c.Status == ChangeManual || businessProfileRefusal(c.Error)) {
			o.recheckProfile(ctx, ads, a, r)
			continue
		}
		what := "Checked again; nothing for MarketFlow to send this time (see the reason above)"
		if c.CampaignID != "" {
			off, known := paused[c.CampaignID]
			if !known {
				st, err := ads.CampaignStatus(ctx, a.ExternalID, c.CampaignID)
				off = err == nil && st == "PAUSED"
				paused[c.CampaignID] = off
			}
			if off {
				what = "Checked again; this campaign is paused, so nothing was sent. MarketFlow does it once the campaign runs, or now with Try again"
			}
		}
		o.note(ctx, r, c, what)
	}
}

// RetryOne is Try again on one record: that change is tried once more now (the 7-day wait does not
// apply), and the record is returned as it then is.
func (o *AutoOptimiser) RetryOne(ctx context.Context, a *ent.ConnectedAccount, row *ent.AuditLog) (Change, error) {
	if a.AccountType == typeMeta || a.AccountType == typeYouTube || a.AccountType == typeTikTok {
		return o.ownRetryOne(ctx, a, row) // meta_adsets.go
	}
	ads, err := o.H.googleAds(ctx, a)
	if err != nil {
		return Change{}, err
	}
	return o.retryOne(ctx, ads, a, row)
}

func (o *AutoOptimiser) retryOne(ctx context.Context, ads google.Ads, a *ent.ConnectedAccount, row *ent.AuditLog) (Change, error) {
	ctx = WithOwnerRetry(ctx)
	c := changeOf(row)
	if !retried(c.Status) {
		return c, errNotNow
	}
	was := payloadJSON(row)
	t, err := o.H.DB.Tenant.Get(ctx, a.TenantID)
	if err != nil {
		return c, err
	}
	ads = ads.ForCampaign(c.CampaignID) // this campaign only, paused or not
	switch {
	case c.Kind == KindLeadPage && (c.Status == ChangeManual || businessProfileRefusal(c.Error)):
		o.recheckProfile(ctx, ads, a, row) // the write is never sent again; the group is re-read
	case c.Kind == KindLeadForm:
		err = o.leadForm(ctx, ads, a, t, google.AssetGroup{CampaignID: c.CampaignID, CampaignName: c.CampaignName}, "")
	case c.Kind == KindExclusions:
		err = o.exclusions(ctx, ads, a, true)
	case c.Kind == KindConversions:
		err = o.conversions(ctx, ads, a)
	case c.Kind == KindAutomation && strings.Contains(c.Key, ":url_expansion:"):
		err = o.expansionOff(ctx, ads, a, c.CampaignID, c.CampaignName)
	case c.Kind == KindAutomation:
		err = o.automation(ctx, ads, a)
	case c.Kind == KindLeadPage, c.Kind == KindLeadFunnel:
		err = o.leadReady(ctx, ads, a, t, LeadReadyOptions{CampaignID: c.CampaignID})
	case c.Kind == KindCustomerMatch:
		err = o.RetryCustomerMatch(ctx, a) // a refresh that gave up starts over now
	case c.Kind == KindCustomerMatchSignal:
		err = o.attachList(ctx, ads, a, cmStateOf(a).ListID)
	default:
		err = o.runGoogle(ctx, ads, a)
	}
	// The record as it now is; untouched means MarketFlow had nothing to send.
	fresh, ferr := o.H.DB.AuditLog.Get(ctx, row.ID)
	if ferr != nil {
		return c, err
	}
	now := changeOf(fresh)
	if payloadJSON(fresh) == was && retried(now.Status) && (now.Kind != KindLeadPage || now.Status == ChangeFailed && !businessProfileRefusal(now.Error)) {
		o.note(ctx, fresh, now, "Tried again; nothing for MarketFlow to send this time (see the reason above)")
		if f2, e2 := o.H.DB.AuditLog.Get(ctx, row.ID); e2 == nil {
			now = changeOf(f2)
		}
	}
	return now, err
}

// payloadJSON is a record's payload as text, to tell whether a pass changed it.
func payloadJSON(r *ent.AuditLog) string {
	b, _ := json.Marshal(r.Payload)
	return string(b)
}

// snapshot is each open record's payload before a pass.
func snapshot(rows []*ent.AuditLog) map[string]string {
	out := make(map[string]string, len(rows))
	for _, r := range rows {
		out[r.ID.String()] = payloadJSON(r)
	}
	return out
}
