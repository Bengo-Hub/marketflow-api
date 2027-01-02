package adsmanager

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/bengobox/marketflow-api/internal/encryption"
	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/connectedaccount"
	"github.com/bengobox/marketflow-api/internal/integrations/meta"
	"github.com/bengobox/marketflow-api/internal/platform/adaccounts"
	"github.com/google/uuid"
)

// AccountFunds is what a paid autopilot run reads on the agent's Meta ad account before it makes
// anything (Sprint 20): the same quote the boost wizard and the launch worker build, sized for one
// ad's budget and period.
type AccountFunds struct {
	ConnectedID string `json:"connected_account_id"`
	Quote       Quote  `json:"quote"`
}

var (
	// ErrNoAdAccount means none of the agent's accounts is an active Meta ad account.
	ErrNoAdAccount = errors.New("the agent has no connected Meta ad account")
	// ErrAdAccountToken means the ad account's token cannot be read; it must be connected again.
	ErrAdAccountToken = errors.New("the Meta ad account needs to be connected again")
)

// CheckFunds quotes budget (whole units) over days on the account ads run on among connIDs
// (platform/adaccounts), with a live read of its status and balance on Meta. A Meta error is returned as is.
func CheckFunds(ctx context.Context, db *ent.Client, keys *encryption.KeyProvider, m *meta.Client,
	tenantID uuid.UUID, connIDs []string, budget int64, days int) (AccountFunds, error) {
	ids := make([]uuid.UUID, 0, len(connIDs))
	for _, s := range connIDs {
		if id, err := uuid.Parse(s); err == nil {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return AccountFunds{}, ErrNoAdAccount
	}
	rows, err := db.ConnectedAccount.Query().
		Where(connectedaccount.IDIn(ids...), connectedaccount.TenantIDEQ(tenantID),
			connectedaccount.AccountTypeEQ("meta_ad_account"), connectedaccount.StatusEQ("active")).
		Order(ent.Asc(connectedaccount.FieldCreatedAt)).All(ctx)
	if err != nil {
		return AccountFunds{}, err
	}
	var prefs adaccounts.Prefs
	if t, err := db.Tenant.Get(ctx, tenantID); err == nil {
		prefs = adaccounts.Read(t.Metadata)
	}
	acc := prefs.Pick(adaccounts.Meta, rows, "")
	if acc == nil {
		return AccountFunds{}, ErrNoAdAccount
	}
	out := AccountFunds{ConnectedID: acc.ID.String()}
	if keys == nil || acc.TokenCiphertext == "" {
		return out, ErrAdAccountToken
	}
	tok, err := keys.Decrypt(ctx, acc.TokenCiphertext)
	if err != nil || tok == "" {
		return out, ErrAdAccountToken
	}
	health, err := m.AdAccountHealth(ctx, tok, acc.ExternalID)
	if err != nil {
		return out, err
	}
	out.Quote = BuildQuote(health, budget, days, 0)
	if out.Quote.Shortfall > 0 {
		out.Quote.TaxPercent = PrepaidTax(ctx, db, health)
	}
	return out, nil
}

// PaidRunReady says whether a paid autopilot run may make its next ad on this quote, and if not,
// why in plain words. A card on threshold billing or a prepaid balance that covers the budget is
// ready. A prepaid account short of the budget, or one with a blocker, is not. A prepaid account
// whose balance Meta does not show is ready to draft: its boost still waits at launch for the
// owner's "I've paid" before anything goes live, so nothing unfunded can start.
func (f AccountFunds) PaidRunReady() (bool, string) {
	q := f.Quote
	if len(q.Blockers) > 0 {
		return false, q.Blockers[0]
	}
	if q.Funding == FundingNeeded {
		return false, fmt.Sprintf("each ad needs %s and the ad account has %s; %s",
			money(q.Budget, q.Currency), money(q.Balance, q.Currency), q.topUp())
	}
	return true, ""
}

// BillingURL is Meta's billing hub for an ad account, where Meta offers M-Pesa on KES accounts.
// The same link is built in marketflow-ui (lib/api/ads.ts metaBillingURL); it is not in Meta's
// API docs, so both change together if Meta moves it.
// Without an account it opens the hub itself, where the person chooses one.
func BillingURL(adAccountID string) string {
	const hub = "https://business.facebook.com/billing_hub/payment_settings/"
	id := strings.TrimPrefix(adAccountID, "act_")
	if id == "" {
		return hub
	}
	return hub + "?asset_id=" + url.QueryEscape(id)
}
