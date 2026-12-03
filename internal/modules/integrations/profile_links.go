package integrations

import (
	"context"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/connectedaccount"
	"github.com/bengobox/marketflow-api/internal/modules/tenant/metastore"
)

// Connecting a YouTube channel, TikTok account, Facebook Page or Instagram account fills the
// matching link on the business's public profile (owner, 2026-12-02): the tenant metadata
// "socials" keys youtube, tiktok, facebook and instagram. Only an empty link is filled; a link
// the business typed is never replaced (metastore.FillEmptyIn).

const (
	socialsMetadataKey = "socials"
	// metaUsername is the TikTok @handle on a creator row (only with the user.info.profile scope).
	metaUsername = "username"

	profileLinksBatch      = 500
	profileLinksMaxBatches = 200 // at most 100k connected accounts per run
	profileLinksClaimKey   = "marketflow:fixup:profile-links-from-connections:2026-12-03"
)

// profileLinkTypes are the account types that give a public profile link.
var profileLinkTypes = []string{AccountYouTubeChannel, AccountTikTokCreator, AccountFacebookPage, AccountInstagramBusiness}

// profileLink is the public link of one connected account: the socials key and the URL. ok is
// false when the row does not hold enough to build one (a TikTok account without its username).
func profileLink(accountType, externalID, displayName string, md map[string]any) (key, link string, ok bool) {
	str := func(k string) string {
		s, _ := md[k].(string)
		return strings.TrimSpace(s)
	}
	externalID = strings.TrimSpace(externalID)
	switch accountType {
	case AccountYouTubeChannel:
		// The channel's @handle (customUrl) reads better; the channel id always works.
		if h := str("handle"); strings.HasPrefix(h, "@") && len(h) > 1 {
			return "youtube", "https://www.youtube.com/" + url.PathEscape(h), true
		}
		if externalID != "" {
			return "youtube", "https://www.youtube.com/channel/" + url.PathEscape(externalID), true
		}
	case AccountTikTokCreator:
		if u := strings.TrimPrefix(str(metaUsername), "@"); u != "" {
			return "tiktok", "https://www.tiktok.com/@" + url.PathEscape(u), true
		}
	case AccountFacebookPage:
		if externalID != "" {
			return "facebook", "https://www.facebook.com/" + url.PathEscape(externalID), true
		}
	case AccountInstagramBusiness:
		// The Instagram row's display name is the account's username (metaAccounts).
		if u := strings.TrimPrefix(strings.TrimSpace(displayName), "@"); u != "" && !strings.ContainsAny(u, " /") {
			return "instagram", "https://www.instagram.com/" + url.PathEscape(u), true
		}
	}
	return "", "", false
}

// profileLinks are the links the accounts give, the first account of each kind winning.
func profileLinks(accounts []account) map[string]string {
	out := map[string]string{}
	for _, a := range accounts {
		if k, link, ok := profileLink(a.Type, a.ExternalID, a.DisplayName, a.Metadata); ok && out[k] == "" {
			out[k] = link
		}
	}
	return out
}

// fillProfileLinks fills the tenant's empty profile links from the accounts just connected. Best
// effort: a failure is logged and never fails the connect.
func (h *Handler) fillProfileLinks(ctx context.Context, tenantID uuid.UUID, accounts []account) {
	links := profileLinks(accounts)
	if len(links) == 0 {
		return
	}
	if err := metastore.FillEmptyIn(ctx, h.db, tenantID, socialsMetadataKey, links); err != nil {
		h.logger.Warn("profile links not filled", zap.String("tenant", tenantID.String()), zap.Error(err))
	}
}

// BackfillProfileLinks is a one-off fixup on deploy: every tenant's active connected accounts
// fill its empty profile links, as a connect does now. It runs once fleet-wide (claim nil runs it
// here) and is idempotent, since only empty links are filled.
func BackfillProfileLinks(ctx context.Context, db *ent.Client, claim func(ctx context.Context, key string, ttl time.Duration) bool, logger *zap.Logger) {
	if claim != nil && !claim(ctx, profileLinksClaimKey, 30*24*time.Hour) {
		return
	}
	accounts, tenants, failed, err := FillProfileLinks(ctx, db)
	if err != nil {
		logger.Warn("profile links fixup stopped", zap.Error(err))
	}
	logger.Info("profile links fixup", zap.Int("accounts", accounts), zap.Int("tenants", tenants), zap.Int("failed", failed))
}

// FillProfileLinks walks the active connected accounts by id in bounded batches and fills each
// tenant's empty links. accounts counts the rows that gave a link, tenants the tenants written.
func FillProfileLinks(ctx context.Context, db *ent.Client) (accounts, tenants, failed int, err error) {
	perTenant := map[uuid.UUID]map[string]string{}
	after := uuid.Nil
	for batch := 0; batch < profileLinksMaxBatches; batch++ {
		rows, err := db.ConnectedAccount.Query().Where(connectedaccount.IDGT(after),
			connectedaccount.StatusEQ("active"), connectedaccount.AccountTypeIn(profileLinkTypes...)).
			Order(ent.Asc(connectedaccount.FieldID)).Limit(profileLinksBatch).All(ctx)
		if err != nil {
			return accounts, tenants, failed, err
		}
		for _, r := range rows {
			after = r.ID
			k, link, ok := profileLink(r.AccountType, r.ExternalID, r.DisplayName, r.Metadata)
			if !ok {
				continue
			}
			accounts++
			if perTenant[r.TenantID] == nil {
				perTenant[r.TenantID] = map[string]string{}
			}
			if perTenant[r.TenantID][k] == "" {
				perTenant[r.TenantID][k] = link
			}
		}
		if len(rows) < profileLinksBatch {
			break
		}
	}
	for tid, links := range perTenant {
		if ctx.Err() != nil {
			return accounts, tenants, failed, ctx.Err()
		}
		if err := metastore.FillEmptyIn(ctx, db, tid, socialsMetadataKey, links); err != nil {
			failed++
			continue
		}
		tenants++
	}
	return accounts, tenants, failed, nil
}
