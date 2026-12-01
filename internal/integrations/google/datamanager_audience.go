package google

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// Customer Match through the Data Manager API (plan section N, owner 2026-12-01). The Google Ads
// API stopped taking new Customer Match adopters on 2026-04-01 (OfflineUserDataJobService answers
// CUSTOMER_NOT_ALLOWLISTED_FOR_THIS_FEATURE): developers.google.com/ads/blog/posts/2026/03/changes-to-customer-match-support-in .
// Shapes read 2026-12-01 from developers.google.com/data-manager/api:
//   - a list: POST /v1/{parent=accountTypes/*/accounts/*}/userLists with displayName (unique in the
//     account), description, membershipDuration ("<seconds>s", whole days), and ingestedUserListInfo
//     {uploadKeyTypes: ["CONTACT_ID"], contactIdInfo: {dataSourceType: DATA_SOURCE_TYPE_FIRST_PARTY}};
//     the answer is the UserList with its id (devguides/audiences/google-ads/customer-match/create-audience);
//   - members: POST /v1/audienceMembers:ingest and :remove with destinations (operatingAccount,
//     loginAccount, productDestinationId = the list id), audienceMembers[].userData.userIdentifiers
//     ([{emailAddress}, {phoneNumber}], one entry per identifier), encoding HEX, and on ingest
//     termsOfService.customerMatchTermsOfServiceStatus ACCEPTED; at most 10,000 members per
//     request (reference/rest/v1/audienceMembers/ingest, AudienceMember);
//   - normalising and hashing (devguides/concepts/formatting): emails lower case with all
//     whitespace trimmed, and for gmail.com and googlemail.com the dots and anything from a plus
//     sign removed before the @; phones in E.164 with the plus and country code; SHA-256, hex.
// The OAuth scope is ScopeDataManager, which Google Ads connections already ask for.

// MaxAudienceMembers is Google's limit of members in one ingest request.
const MaxAudienceMembers = 10000

// DMUserList is a Customer Match list made through Data Manager.
type DMUserList struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// AudienceMember is one person's hashed identifiers (hex SHA-256); either may be empty.
type AudienceMember struct {
	EmailHash string
	PhoneHash string
}

// NormaliseEmail is Google's normal form of an email address ("" when it is not one).
func NormaliseEmail(s string) string {
	s = strings.ToLower(strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return -1
		}
		return r
	}, s))
	local, domain, ok := strings.Cut(s, "@")
	if !ok || local == "" || domain == "" || strings.Contains(domain, "@") || !strings.Contains(domain, ".") {
		return ""
	}
	if domain == "gmail.com" || domain == "googlemail.com" {
		if i := strings.Index(local, "+"); i >= 0 {
			local = local[:i]
		}
		local = strings.ReplaceAll(local, ".", "")
		if local == "" {
			return ""
		}
	}
	return local + "@" + domain
}

// NormalisePhone is a phone number in E.164 ("+" and 8 to 15 digits). A number without a country
// code takes defaultCC (digits, e.g. "254"), its leading trunk zero dropped; "" when it cannot be
// made one.
func NormalisePhone(s, defaultCC string) string {
	s = strings.TrimSpace(s)
	plus := strings.HasPrefix(s, "+")
	var d strings.Builder
	for _, r := range s {
		if r >= '0' && r <= '9' {
			d.WriteRune(r)
		}
	}
	digits := d.String()
	switch {
	case plus:
	case strings.HasPrefix(digits, "00"):
		digits = digits[2:]
	case defaultCC != "" && strings.HasPrefix(digits, "0"):
		digits = defaultCC + strings.TrimLeft(digits, "0")
	case defaultCC != "" && !strings.HasPrefix(digits, defaultCC):
		digits = defaultCC + digits
	}
	if len(digits) < 8 || len(digits) > 15 || digits[0] == '0' {
		return ""
	}
	return "+" + digits
}

// HashHex is the SHA-256 of a normalised identifier in lower-case hex ("" for "").
func HashHex(normalised string) string {
	if normalised == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(normalised))
	return hex.EncodeToString(sum[:])
}

func (d DataManager) account(customerID string) map[string]any {
	return map[string]any{"accountType": dmAccountType, "accountId": CustomerDigits(customerID)}
}

// dmDo is do with up to dmAttempts tries for a busy or failing server, waiting 1, 2, 4 s with up
// to a quarter of jitter. A refusal is returned at once.
func (d DataManager) dmDo(ctx context.Context, method, path string, body, out any) error {
	for i := 1; ; i++ {
		err := d.do(ctx, method, path, body, out)
		var de *DataManagerError
		if err == nil || i == dmAttempts || ctx.Err() != nil || (errors.As(err, &de) && !de.retryable()) {
			return err
		}
		wait := time.Second << (i - 1)
		d.sleep(ctx, wait+time.Duration(rand.Int64N(int64(wait/4)+1)))
	}
}

// CreateUserList makes a first-party contact list in the account. loginCustomer is the manager
// the connection signs in through ("" for direct access). membershipDays is how long a person
// stays without being sent again (1 to 540).
func (d DataManager) CreateUserList(ctx context.Context, customerID, loginCustomer, name, description string, membershipDays int) (DMUserList, error) {
	cid := CustomerDigits(customerID)
	if cid == "" || strings.TrimSpace(name) == "" {
		return DMUserList{}, fmt.Errorf("data manager: a list needs the account and a name")
	}
	membershipDays = max(1, min(membershipDays, 540))
	body := map[string]any{"displayName": name, "description": description,
		"membershipDuration": strconv.Itoa(membershipDays*86400) + "s",
		"ingestedUserListInfo": map[string]any{"uploadKeyTypes": []string{"CONTACT_ID"},
			"contactIdInfo": map[string]any{"dataSourceType": "DATA_SOURCE_TYPE_FIRST_PARTY"}}}
	var out DMUserList
	path := "/accountTypes/" + dmAccountType + "/accounts/" + cid + "/userLists"
	if err := d.withLogin(loginCustomer, cid).dmDo(ctx, http.MethodPost, path, body, &out); err != nil {
		return DMUserList{}, err
	}
	if out.ID == "" && out.Name != "" {
		out.ID = out.Name[strings.LastIndex(out.Name, "/")+1:]
	}
	if out.ID == "" {
		return DMUserList{}, fmt.Errorf("data manager made no list")
	}
	return out, nil
}

// DeleteUserList deletes a list MarketFlow made (Undo of Customer Match).
func (d DataManager) DeleteUserList(ctx context.Context, customerID, loginCustomer, listID string) error {
	cid := CustomerDigits(customerID)
	if cid == "" || !digitsOnly.MatchString(listID) {
		return fmt.Errorf("data manager: %q is not a list id", listID)
	}
	var out struct{}
	return d.withLogin(loginCustomer, cid).dmDo(ctx, http.MethodDelete, "/accountTypes/"+dmAccountType+"/accounts/"+cid+"/userLists/"+listID, nil, &out)
}

// withLogin sends the manager the connection signs in through as the login-account header.
func (d DataManager) withLogin(loginCustomer, cid string) DataManager {
	if l := CustomerDigits(loginCustomer); l != "" && l != cid {
		d.LoginAccount = l
	}
	return d
}

// SyncResult is what one ingest or remove sent.
type SyncResult struct {
	Sent       int      `json:"sent"`
	RequestIDs []string `json:"request_ids,omitempty"`
	Warnings   []string `json:"warnings,omitempty"`
}

// IngestMembers adds members to a list in requests of at most MaxAudienceMembers. termsAccepted
// is the business's acceptance of Google's Customer Match terms (the owner's Approve).
func (d DataManager) IngestMembers(ctx context.Context, customerID, loginCustomer, listID string, members []AudienceMember, termsAccepted bool) (SyncResult, error) {
	if !termsAccepted {
		return SyncResult{}, errors.New("data manager: the Customer Match terms were not accepted")
	}
	return d.members(ctx, "/audienceMembers:ingest", customerID, loginCustomer, listID, members, true)
}

// RemoveMembers takes members out of a list (people who opted out).
func (d DataManager) RemoveMembers(ctx context.Context, customerID, loginCustomer, listID string, members []AudienceMember) (SyncResult, error) {
	return d.members(ctx, "/audienceMembers:remove", customerID, loginCustomer, listID, members, false)
}

func (d DataManager) members(ctx context.Context, path, customerID, loginCustomer, listID string, members []AudienceMember, ingest bool) (SyncResult, error) {
	cid := CustomerDigits(customerID)
	if cid == "" || !digitsOnly.MatchString(listID) {
		return SyncResult{}, fmt.Errorf("data manager: %q is not a list id", listID)
	}
	dest := map[string]any{"operatingAccount": d.account(cid), "productDestinationId": listID}
	if l := CustomerDigits(loginCustomer); l != "" && l != cid {
		dest["loginAccount"] = d.account(l)
	}
	var res SyncResult
	for start := 0; start < len(members); start += MaxAudienceMembers {
		batch := members[start:min(start+MaxAudienceMembers, len(members))]
		list := make([]map[string]any, 0, len(batch))
		for _, m := range batch {
			var ids []map[string]any
			if m.EmailHash != "" {
				ids = append(ids, map[string]any{"emailAddress": m.EmailHash})
			}
			if m.PhoneHash != "" {
				ids = append(ids, map[string]any{"phoneNumber": m.PhoneHash})
			}
			if len(ids) > 0 {
				list = append(list, map[string]any{"userData": map[string]any{"userIdentifiers": ids}})
			}
		}
		if len(list) == 0 {
			continue
		}
		body := map[string]any{"destinations": []any{dest}, "audienceMembers": list, "encoding": "HEX"}
		if ingest {
			body["termsOfService"] = map[string]any{"customerMatchTermsOfServiceStatus": "ACCEPTED"}
		}
		var out struct {
			RequestID     string `json:"requestId"`
			FieldWarnings []struct {
				Field       string `json:"field"`
				Reason      string `json:"reason"`
				Description string `json:"description"`
			} `json:"fieldWarnings"`
		}
		if err := d.dmDo(ctx, http.MethodPost, path, body, &out); err != nil {
			return res, err
		}
		res.Sent += len(list)
		if out.RequestID != "" {
			res.RequestIDs = append(res.RequestIDs, out.RequestID)
		}
		for _, w := range out.FieldWarnings {
			res.Warnings = append(res.Warnings, strings.TrimSpace(w.Field+" "+w.Reason+" "+w.Description))
		}
	}
	return res, nil
}
