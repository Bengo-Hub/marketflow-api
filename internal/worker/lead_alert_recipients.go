package worker

import (
	"context"
	"net/mail"
	"strings"
	"time"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/modules/marketingos"
	"github.com/bengobox/marketflow-api/internal/modules/rbac"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
)

// Lead alerts go to the business's own mailbox, not to every admin's personal address (owner,
// 9 and 10 December 2026: Codevertex's new-lead alerts reached a personal Gmail because that
// account is an admin of the tenant). The first of these that holds an address wins:
//  1. leads.alert_email, the tenant's own setting (one or more addresses, comma separated);
//  2. the tenant's sales mailbox in auth-api, else its contact email there (SSO owns the tenant
//     profile; a business names sales, legal and billing addresses in it, owner 10 December 2026);
//  3. the MarketFlow profile's contact_email;
//  4. the tenant's admins (marketflow_admin, fbo_owner), as before.

// keyLeadAlertEmail is the tenant setting naming where lead alerts go.
const keyLeadAlertEmail = "leads.alert_email"

// accountFactsFor reads the tenant's auth-api profile; set once by SetAccountFacts.
var accountFactsFor marketingos.AccountSource

// SetAccountFacts wires the auth-api profile reader the lead alerts use.
func SetAccountFacts(f marketingos.AccountSource) { accountFactsFor = f }

// leadAlertRecipients is where a tenant's lead, booking and hand-off alerts go.
func leadAlertRecipients(ctx context.Context, db *ent.Client, t *ent.Tenant) ([]string, error) {
	if got := emailList(svcconfig.TenantValue(ctx, db, t.ID, keyLeadAlertEmail)); len(got) > 0 {
		return got, nil
	}
	if accountFactsFor != nil {
		actx, cancel := context.WithTimeout(ctx, 3*time.Second)
		a, err := accountFactsFor(actx, t.Slug)
		cancel()
		if got := emailList(a.Mailbox("sales")); err == nil && len(got) > 0 {
			return got, nil
		}
	}
	if e, _ := t.Metadata["contact_email"].(string); len(emailList(e)) > 0 {
		return emailList(e), nil
	}
	return rbac.TenantAdminEmails(ctx, db, t.ID, rbac.NoticeRoles)
}

// emailList reads one or more addresses (comma, semicolon or space separated), valid ones only,
// at most 5.
func emailList(s string) []string {
	var out []string
	seen := map[string]bool{}
	for _, part := range strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ';' || r == ' ' || r == '\n' }) {
		a, err := mail.ParseAddress(strings.TrimSpace(part))
		if err != nil {
			continue
		}
		k := strings.ToLower(a.Address)
		if !seen[k] && len(out) < 5 {
			seen[k] = true
			out = append(out, a.Address)
		}
	}
	return out
}
