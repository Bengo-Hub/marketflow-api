package adsetup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"strconv"
	"strings"
	"time"

	entsql "entgo.io/ent/dialect/sql"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/auditlog"
	"github.com/bengobox/marketflow-api/internal/ent/contact"
	"github.com/bengobox/marketflow-api/internal/integrations/google"
	"github.com/bengobox/marketflow-api/internal/modules/contacts"
	"github.com/bengobox/marketflow-api/internal/modules/googleads"
	"github.com/bengobox/marketflow-api/internal/platform/adtier"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
)

// Customer Match from consented contacts (plan section N, owner 2026-12-01; Pro, adtier.CRMSignals):
//   - who goes in: contacts with a marketing opt-in the business recorded the source of
//     (consent_source set and not legacy_unverified) who did not opt out; the email only with the
//     email opt-in, the phone only with the SMS and WhatsApp opt-in. A lead's consent lives on its
//     contact. Nothing else is sent: SHA-256 of Google's normal form, hex;
//   - the first time, one card: Approve accepts Google's Customer Match terms for the account,
//     makes the list through the Data Manager API, uploads it and adds it to every running
//     Performance Max asset group's audience signal (one change per group, each with Undo);
//   - every refresh_days (7) the daily run sends the list again and removes the identifiers of
//     people who opted out or whose opt-in was switched off (contacts carry customer_match_at once
//     sent). A person MarketFlow can no longer name (erased) leaves the list when Google's
//     membership runs out (membership_days, 45), as everyone not sent again does;
//   - a refresh runs under a cross-replica claim; each Data Manager call is tried 3 times (1, 2,
//     4 s with jitter); a failed refresh waits 1, 2, 4... days with jitter and after max_attempts
//     (5) stops with a refused card the owner can Try again;
//   - eligibility: Google has no API field for it. Every policy-compliant account with a good
//     payment history may use customer lists for observation and as signals; only the Targeting
//     setting needs 90 days and USD 50,000 (support.google.com/google-ads/answer/6299717). So
//     MarketFlow asks Google: a refusal to make the list is shown on the card in Google's words.

// Service config keys (platform row, tenant row over it).
const (
	KeyCustomerMatch    = "ads.customer_match"                 // on (default) or off
	KeyCMRefreshDays    = "ads.customer_match.refresh_days"    // default 7, 1 to 30
	KeyCMMembershipDays = "ads.customer_match.membership_days" // default 45, 8 to 540
	KeyCMMaxAttempts    = "ads.customer_match.max_attempts"    // default 5, 1 to 10
)

// Change kinds.
const (
	KindCustomerMatch       = "google_customer_match"
	KindCustomerMatchSignal = "google_customer_match_signal"
)

// metaCM is the account metadata key of the Customer Match state; contactCMKey marks a contact
// whose identifiers were sent.
const (
	metaCM       = "customer_match"
	contactCMKey = "customer_match_at"
)

// cmListName is the list's name in Google Ads.
const cmListName = "MarketFlow customers (consented)"

// CMState is an account's Customer Match state.
type CMState struct {
	ListID      string `json:"list_id,omitempty"`
	ListName    string `json:"list_name,omitempty"`
	Status      string `json:"status,omitempty"` // active, failed, off
	ApprovedAt  string `json:"approved_at,omitempty"`
	ApprovedBy  string `json:"approved_by,omitempty"`
	LastRefresh string `json:"last_refresh,omitempty"`
	NextAt      string `json:"next_at,omitempty"`
	Failures    int    `json:"failures,omitempty"`
	Error       string `json:"error,omitempty"`
	Members     int    `json:"members,omitempty"`
	Removed     int    `json:"removed,omitempty"`
}

func cmStateOf(a *ent.ConnectedAccount) CMState {
	var s CMState
	if raw, ok := a.Metadata[metaCM]; ok {
		b, _ := json.Marshal(raw)
		_ = json.Unmarshal(b, &s)
	}
	return s
}

func (o *AutoOptimiser) saveCM(ctx context.Context, a *ent.ConnectedAccount, s CMState) {
	if err := googleads.PatchMetadata(ctx, o.H.DB, a.ID, map[string]any{metaCM: s}); err != nil {
		o.Logger.Warn("customer match: state not kept", zap.Error(err))
	}
	if a.Metadata == nil {
		a.Metadata = map[string]any{}
	}
	b, _ := json.Marshal(s)
	var m map[string]any
	_ = json.Unmarshal(b, &m)
	a.Metadata[metaCM] = m
}

func cmInt(ctx context.Context, db *ent.Client, tid uuid.UUID, key string, def, lo, hi int) int {
	n, err := strconv.Atoi(strings.TrimSpace(svcconfig.Value(ctx, db, tid, key)))
	if err != nil || n < lo || n > hi {
		return def
	}
	return n
}

// cmPlan is what a refresh sends: identifiers to add and to remove, and the contacts behind them.
type cmPlan struct {
	Add, Remove     []google.AudienceMember
	Sent, Withdrawn []uuid.UUID
}

// consentRecorded reports an opt-in whose source the business recorded.
func consentRecorded(meta map[string]any) bool {
	s, _ := meta["consent_source"].(string)
	s = strings.TrimSpace(s)
	return s != "" && s != "legacy_unverified"
}

// cmMembers reads who goes in and who comes out (at most 50,000 contacts a run).
func (o *AutoOptimiser) cmMembers(ctx context.Context, t *ent.Tenant) (cmPlan, error) {
	rows, err := o.H.DB.Contact.Query().
		Where(contact.TenantID(t.ID), func(s *entsql.Selector) {
			s.Where(entsql.Or(entsql.EQ(s.C(contact.FieldSubscribedEmail), true), entsql.EQ(s.C(contact.FieldSubscribedSms), true),
				entsql.P(func(b *entsql.Builder) { b.WriteString(s.C(contact.FieldMetadata) + " ? '" + contactCMKey + "'") })))
		}).
		Order(ent.Asc(contact.FieldCreatedAt)).Limit(50000).All(ctx)
	if err != nil {
		return cmPlan{}, err
	}
	cc := "254"
	if t.Country != nil {
		cc = dialCode(*t.Country)
	}
	var p cmPlan
	for _, c := range rows {
		email, phone := "", ""
		if c.Email != nil {
			email = google.HashHex(google.NormaliseEmail(*c.Email))
		}
		if c.Phone != nil {
			phone = google.HashHex(google.NormalisePhone(*c.Phone, cc))
		}
		out, _ := c.Metadata[contacts.OptedOutKey].(map[string]any)
		ok := consentRecorded(c.Metadata) && !contacts.OptedOut([]*ent.Contact{c})
		in := google.AudienceMember{}
		if ok && c.SubscribedEmail && out["email"] == nil {
			in.EmailHash = email
		}
		if ok && c.SubscribedSms && out["phone"] == nil {
			in.PhoneHash = phone
		}
		if in.EmailHash != "" || in.PhoneHash != "" {
			p.Add, p.Sent = append(p.Add, in), append(p.Sent, c.ID)
		}
		if _, was := c.Metadata[contactCMKey]; !was {
			continue
		}
		// Sent before: whatever may not go in now comes out.
		gone := google.AudienceMember{}
		if in.EmailHash == "" {
			gone.EmailHash = email
		}
		if in.PhoneHash == "" {
			gone.PhoneHash = phone
		}
		if gone.EmailHash != "" || gone.PhoneHash != "" {
			p.Remove = append(p.Remove, gone)
		}
		if in.EmailHash == "" && in.PhoneHash == "" {
			p.Withdrawn = append(p.Withdrawn, c.ID)
		}
	}
	return p, nil
}

// markContacts sets (or with at "" clears) customer_match_at on contacts.
func (o *AutoOptimiser) markContacts(ctx context.Context, tid uuid.UUID, ids []uuid.UUID, at string) {
	for start := 0; start < len(ids); start += 1000 {
		batch := ids[start:min(start+1000, len(ids))]
		list := make([]string, len(batch))
		for i, id := range batch {
			list[i] = id.String()
		}
		arr := "{" + strings.Join(list, ",") + "}"
		var err error
		if at == "" {
			_, err = o.H.DB.ExecContext(ctx, `UPDATE contacts SET metadata = metadata - '`+contactCMKey+`' WHERE tenant_id = $1 AND id = ANY($2::uuid[])`, tid, arr)
		} else {
			_, err = o.H.DB.ExecContext(ctx, `UPDATE contacts SET metadata = (CASE WHEN jsonb_typeof(metadata) = 'object' THEN metadata ELSE '{}'::jsonb END) ||
				jsonb_build_object('`+contactCMKey+`', $3::text) WHERE tenant_id = $1 AND id = ANY($2::uuid[])`, tid, arr, at)
		}
		if err != nil {
			o.Logger.Warn("customer match: contacts not marked", zap.Error(err))
		}
	}
}

// dataManager is the account's Data Manager caller (the Google Ads connection's token).
func (h *Handler) dataManager(ctx context.Context, a *ent.ConnectedAccount) (google.DataManager, error) {
	if len(a.Scopes) > 0 && !google.HasScopes(a.Scopes, []string{google.ScopeDataManager}) {
		return google.DataManager{}, google.ErrReconnect
	}
	var tok string
	var err error
	if h.dmToken != nil {
		tok, err = h.dmToken(ctx, a) // tests
	} else if h.Tokens != nil {
		tok, err = h.Tokens.AccessToken(ctx, a)
	} else {
		err = errors.New("no Google token source")
	}
	if err != nil {
		return google.DataManager{}, fmt.Errorf("google ads token: %w", err)
	}
	return google.DataManager{HTTP: h.HTTP, Base: h.DMBase, AccessToken: tok, Sleep: h.dmSleep}, nil
}

// customerMatch is the daily step: the first-time card, the weekly refresh, new groups' signals.
func (o *AutoOptimiser) customerMatch(ctx context.Context, ads google.Ads, a *ent.ConnectedAccount, t *ent.Tenant) error {
	s := cmStateOf(a)
	if s.Status == "off" {
		return nil
	}
	if s.ListID == "" {
		return o.offerCustomerMatch(ctx, a, t)
	}
	if s.Status == "failed" || !o.cmDue(ctx, a, s) {
		return o.attachList(ctx, ads, a, s.ListID)
	}
	if o.Claim != nil && !o.Claim(ctx, fmt.Sprintf("marketflow:ads-cm:%s:%d", a.ID, o.now().Unix()/3600), 2*time.Hour) {
		return nil // another replica refreshes this hour
	}
	o.refreshList(ctx, a, t)
	return o.attachList(ctx, ads, a, s.ListID)
}

// cmDue reports a refresh that is due and not waiting after a failure.
func (o *AutoOptimiser) cmDue(ctx context.Context, a *ent.ConnectedAccount, s CMState) bool {
	now := o.now()
	if next, err := time.Parse(time.RFC3339, s.NextAt); err == nil && now.Before(next) {
		return false
	}
	last, err := time.Parse(time.RFC3339, s.LastRefresh)
	every := time.Duration(cmInt(ctx, o.H.DB, a.TenantID, KeyCMRefreshDays, 7, 1, 30)) * 24 * time.Hour
	return err != nil || now.Sub(last) >= every-time.Hour
}

// offerCustomerMatch lists the first-time card when there is someone to send.
func (o *AutoOptimiser) offerCustomerMatch(ctx context.Context, a *ent.ConnectedAccount, t *ent.Tenant) error {
	key := KindCustomerMatch + ":" + a.ID.String()
	if o.settled(ctx, a, key) || o.pending(ctx, a, key) {
		return nil
	}
	p, err := o.cmMembers(ctx, t)
	if err != nil || len(p.Add) == 0 {
		return err
	}
	o.log(ctx, a, Change{Kind: KindCustomerMatch, Key: key, Status: ChangePending, ApproveLabel: "Approve and upload",
		Title: fmt.Sprintf("Use your %d consented contacts as a customer list in Google Ads (Customer Match)", len(p.Add)),
		Points: []string{
			fmt.Sprintf("%d people who agreed to hear from you go in: the email only with the email opt-in, the phone only with the SMS and WhatsApp opt-in.", len(p.Add)),
			"Only their email and phone go, hashed with SHA-256 in Google's normal form, so Google matches them without reading them.",
			"MarketFlow sends the list again every week and takes out anyone who opted out.",
			"The list becomes the audience signal of your running Performance Max asset groups, so Google looks for people like your customers.",
			"Approving accepts Google's Customer Match terms for this account (support.google.com/adspolicy/answer/6299717).",
		}})
	return nil
}

// CustomerMatchAct runs Approve, Dismiss, Undo or a retry on the Customer Match card.
func (o *AutoOptimiser) CustomerMatchAct(ctx context.Context, ads google.Ads, a *ent.ConnectedAccount, c Change, action, who string) (Change, error) {
	stamp := action + " on " + o.now().UTC().Format("2 Jan 2006 15:04") + " UTC"
	switch {
	case action == "dismiss" && (c.Status == ChangePending || c.Status == ChangeFailed):
		c.Status = ChangeDismissed
	case action == "approve" && c.Status == ChangePending:
		if !o.has(ctx, a, adtier.CRMSignals) {
			return c, errPlan(adtier.CRMSignals)
		}
		t, err := o.H.DB.Tenant.Get(ctx, a.TenantID)
		if err != nil {
			return c, err
		}
		s, err := o.makeList(ctx, a, who)
		if err != nil {
			return c, err
		}
		o.refreshList(ctx, a, t)
		s = cmStateOf(a)
		if s.Status == "failed" {
			return c, errors.New(s.Error)
		}
		if err := o.attachList(ctx, ads, a, s.ListID); err != nil {
			o.Logger.Warn("customer match: list not added to the signals yet", zap.Error(err))
		}
		c.Status, c.Undo = ChangeApplied, map[string]any{"list_id": s.ListID}
		c.Points = append(c.Points, fmt.Sprintf("List \"%s\" made with %d people", s.ListName, s.Members))
	case action == "undo" && c.Status == ChangeApplied:
		if err := o.stopCustomerMatch(ctx, ads, a); err != nil {
			return c, err
		}
		c.Status = ChangeUndone
		c.Points = append(c.Points, "Customer Match stopped: the list left every audience signal and was deleted in Google Ads")
	default:
		return c, errNotNow
	}
	c.Points = append(c.Points, stamp)
	return c, nil
}

// makeList creates the account's list (a new name after an earlier list, which Google keeps).
func (o *AutoOptimiser) makeList(ctx context.Context, a *ent.ConnectedAccount, who string) (CMState, error) {
	dm, err := o.H.dataManager(ctx, a)
	if err != nil {
		return CMState{}, err
	}
	name := cmListName
	if prev := cmStateOf(a); prev.ListName != "" {
		name += " " + o.now().UTC().Format("2006-01-02")
	}
	days := cmInt(ctx, o.H.DB, a.TenantID, KeyCMMembershipDays, 45, 8, 540)
	l, err := dm.CreateUserList(ctx, a.ExternalID, googleads.LoginCustomer(a), name,
		"People who agreed to hear from the business, sent by MarketFlow every week", days)
	if err != nil {
		text, _ := google.PlainUploadError(err)
		return CMState{}, fmt.Errorf("google did not make the list: %s", text)
	}
	s := CMState{ListID: l.ID, ListName: name, Status: "active", ApprovedAt: o.now().UTC().Format(time.RFC3339), ApprovedBy: who}
	o.saveCM(ctx, a, s)
	return s, nil
}

// refreshList sends the list again and removes who may no longer be in it, keeping the outcome
// in the state; a failure waits (1, 2, 4... days with jitter) and gives up after max_attempts.
func (o *AutoOptimiser) refreshList(ctx context.Context, a *ent.ConnectedAccount, t *ent.Tenant) {
	s := cmStateOf(a)
	key := KindCustomerMatch + ":refresh:" + a.ID.String()
	err := func() error {
		p, err := o.cmMembers(ctx, t)
		if err != nil {
			return err
		}
		dm, err := o.H.dataManager(ctx, a)
		if err != nil {
			return err
		}
		login := googleads.LoginCustomer(a)
		if len(p.Add) > 0 {
			if _, err := dm.IngestMembers(ctx, a.ExternalID, login, s.ListID, p.Add, true); err != nil {
				return err
			}
			o.markContacts(ctx, t.ID, p.Sent, o.now().UTC().Format(time.RFC3339))
		}
		if len(p.Remove) > 0 {
			if _, err := dm.RemoveMembers(ctx, a.ExternalID, login, s.ListID, p.Remove); err != nil {
				return err
			}
			o.markContacts(ctx, t.ID, p.Withdrawn, "")
		}
		s.Members, s.Removed = len(p.Add), len(p.Remove)
		return nil
	}()
	now := o.now().UTC()
	if err == nil {
		s.Status, s.Failures, s.NextAt, s.Error, s.LastRefresh = "active", 0, "", "", now.Format(time.RFC3339)
		o.saveCM(ctx, a, s)
		o.resolve(ctx, a, key, "Refreshed again on "+now.Format("2 Jan 2006"))
		return
	}
	text, _ := google.PlainUploadError(err)
	s.Failures++
	s.Error = text
	max := cmInt(ctx, o.H.DB, a.TenantID, KeyCMMaxAttempts, 5, 1, 10)
	if s.Failures >= max {
		// Given up: the list stays as it was sent last; the owner's Try again starts over.
		s.Status, s.NextAt = "failed", ""
		o.log(ctx, a, Change{Kind: KindCustomerMatch, Key: key, Status: ChangeFailed,
			Title:  "Your Customer Match list was not refreshed",
			Error:  fmt.Sprintf("Google refused it %d times: %s", s.Failures, text),
			Points: []string{"MarketFlow stopped trying. Press Try again once the reason is fixed."}})
	} else {
		s.NextAt = now.Add(cmWait(s.Failures, rand.Int64N)).Format(time.RFC3339)
	}
	o.saveCM(ctx, a, s)
	o.Logger.Warn("customer match: refresh failed", zap.String("account", a.ID.String()), zap.Int("failures", s.Failures), zap.String("error", text))
}

// RetryCustomerMatch is Try again on a refresh that gave up: the count starts over and it runs now.
func (o *AutoOptimiser) RetryCustomerMatch(ctx context.Context, a *ent.ConnectedAccount) error {
	s := cmStateOf(a)
	if s.ListID == "" {
		return errNotNow
	}
	s.Status, s.Failures, s.NextAt = "active", 0, ""
	o.saveCM(ctx, a, s)
	t, err := o.H.DB.Tenant.Get(ctx, a.TenantID)
	if err != nil {
		return err
	}
	o.refreshList(ctx, a, t)
	if s = cmStateOf(a); s.Status != "active" {
		return errors.New(s.Error)
	}
	return nil
}

// attachList adds the list to each running asset group's audience signal (one change per group).
func (o *AutoOptimiser) attachList(ctx context.Context, ads google.Ads, a *ent.ConnectedAccount, listID string) error {
	groups, err := ads.AssetGroups(ctx, a.ExternalID)
	if err != nil || len(groups) == 0 {
		return err
	}
	if ok, err := ads.UserListExists(ctx, a.ExternalID, listID); err != nil || !ok {
		return err // Google shows a new list after a while; the next run adds it
	}
	signals, err := ads.Signals(ctx, a.ExternalID, "")
	if err != nil {
		return err
	}
	audience := map[string]string{}
	for _, s := range signals {
		if s.Audience != "" && audience[s.GroupID] == "" {
			audience[s.GroupID] = s.Audience
		}
	}
	userList := google.UserListResource(a.ExternalID, listID)
	for _, g := range groups {
		key := KindCustomerMatchSignal + ":" + g.ID + ":" + listID
		if o.settled(ctx, a, key) {
			continue
		}
		c := Change{CampaignID: g.CampaignID, CampaignName: g.CampaignName, AssetGroupID: g.ID, Kind: KindCustomerMatchSignal, Key: key,
			Title: fmt.Sprintf("Added your customer list to the audience signal of the ad group \"%s\"", g.Name)}
		if rn := audience[g.ID]; rn != "" {
			st, err := ads.Audience(ctx, a.ExternalID, rn)
			if err != nil {
				c.Status, c.Error = ChangeFailed, safeErr(err)
				o.log(ctx, a, c)
				continue
			}
			next, already := google.WithUserList(st.Dimensions, userList)
			if already {
				continue
			}
			if st.Scope != "ASSET_GROUP" {
				// An account-wide audience is shared by other groups: changing it is the owner's call.
				c.Status = ChangeManual
				c.Error = "This asset group's audience signal is an audience used across the account, so MarketFlow does not change it."
				c.Steps = []string{"Open the asset group in Google Ads, edit its audience signal and add the customer list \"" + cmStateOf(a).ListName + "\"."}
				o.log(ctx, a, c)
				continue
			}
			if err := ads.SetAudienceDimensions(ctx, a.ExternalID, rn, next); err != nil {
				c.Status, c.Error = ChangeFailed, safeErr(err)
			} else {
				c.Status, c.Undo = ChangeApplied, map[string]any{"audience": rn, "dimensions": st.Dimensions}
			}
			o.log(ctx, a, c)
			continue
		}
		sig, err := ads.AddUserListSignal(ctx, a.ExternalID, g.ID, userList, clip("MarketFlow customer list "+g.ID, 100))
		if err != nil {
			c.Status, c.Error = ChangeFailed, safeErr(err)
		} else {
			c.Status, c.Undo = ChangeApplied, map[string]any{"signals": []string{sig}}
		}
		o.log(ctx, a, c)
	}
	return nil
}

// undoListSignal takes the list out of one group's signal: the old dimensions back, or the
// signal MarketFlow made removed.
func undoListSignal(ctx context.Context, ads google.Ads, cid string, c Change) error {
	if rn, _ := c.Undo["audience"].(string); rn != "" {
		dims, _ := c.Undo["dimensions"].([]any)
		return ads.SetAudienceDimensions(ctx, cid, rn, dims)
	}
	if l := strsOf(c.Undo["signals"]); len(l) > 0 {
		return ads.RemoveSignals(ctx, cid, l)
	}
	return errNotNow
}

// stopCustomerMatch undoes every group's signal change, deletes the list and stops the refresh.
func (o *AutoOptimiser) stopCustomerMatch(ctx context.Context, ads google.Ads, a *ent.ConnectedAccount) error {
	rows, err := o.H.DB.AuditLog.Query().
		Where(auditlog.TenantIDEQ(a.TenantID), auditlog.EventEQ(EventOptimise), auditlog.SubjectIDEQ(a.ID),
			payloadIs("kind", KindCustomerMatchSignal), payloadIs("status", ChangeApplied)).Limit(200).All(ctx)
	if err != nil {
		return err
	}
	for _, r := range rows {
		c := changeOf(r)
		if err := undoListSignal(ctx, ads, a.ExternalID, c); err != nil {
			return err
		}
		c.Status = ChangeUndone
		_, _ = r.Update().SetPayload(c.payload()).Save(ctx)
	}
	s := cmStateOf(a)
	if s.ListID != "" {
		if dm, err := o.H.dataManager(ctx, a); err == nil {
			if err := dm.DeleteUserList(ctx, a.ExternalID, googleads.LoginCustomer(a), s.ListID); err != nil {
				o.Logger.Warn("customer match: list not deleted", zap.Error(err))
			}
		}
	}
	s.Status, s.NextAt = "off", ""
	o.saveCM(ctx, a, s)
	return nil
}

// cmWait is the wait after a refresh's failures-th failure: 1, 2, 4... days plus up to a tenth of
// jitter, so many accounts that failed together do not all come back at once.
func cmWait(failures int, jitter func(int64) int64) time.Duration {
	wait := 24 * time.Hour * time.Duration(math.Pow(2, float64(failures-1)))
	return wait + time.Duration(jitter(int64(wait/10)))
}
