package creative

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	authclient "github.com/Bengo-Hub/shared-auth-client"
	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/httpapi"
	"github.com/bengobox/marketflow-api/internal/platform/reqid"
)

// CreditsExhaustedCode is the one error code for paid AI work refused because the business has no
// AI credits left (marketflow-ai answers the same code). The UI shows its Buy AI credits prompt.
const CreditsExhaustedCode = "credits_exhausted"

// ErrCreditsExhausted is paid work refused before it is accepted: the business has 0 AI credits.
var ErrCreditsExhausted = errors.New("AI credits are used up; buy a bundle from your billing page to keep going")

// creditsUsedUp is the sentence the owner reads on a credits refusal.
const creditsUsedUp = "Videos, posters and voice-overs need bought AI credits. Buy a bundle from your billing page to keep going."

// CreditBalanceFunc reads a tenant's spendable AI credits: n is -1 when there is no limit, known
// is false when the balance could not be read.
type CreditBalanceFunc func(ctx context.Context, tenantID uuid.UUID) (n int, known bool)

// WithCreditBalance turns on the credits check before paid Studio work is queued (owner,
// 2026-12-03: no AI credits means no paid AI action on any plan). Nil leaves it off (tests).
func (s *Service) WithCreditBalance(fn CreditBalanceFunc) *Service {
	s.creditBalance = fn
	return s
}

// checkCredits refuses paid work when the tenant has a known balance of 0. An unknown balance
// passes: marketflow-ai's charge still refuses work that does not fit. Gating exempt people
// (platform owner, demo, subscription exempt) are never refused here.
func (s *Service) checkCredits(ctx context.Context, tenantID uuid.UUID) error {
	if s.creditBalance == nil {
		return nil
	}
	if c, ok := authclient.ClaimsFromContext(ctx); ok && c != nil && !c.IsService && c.IsGatingExempt() {
		return nil
	}
	if n, known := s.creditBalance(ctx, tenantID); known && n == 0 {
		return ErrCreditsExhausted
	}
	return nil
}

// writeCreditsExhausted answers a credits refusal: 402 with code credits_exhausted.
func writeCreditsExhausted(w http.ResponseWriter) {
	httpapi.Error(w, http.StatusPaymentRequired, CreditsExhaustedCode, creditsUsedUp, nil)
}

// AICreditBalance reads the balance from marketflow-ai's internal credits route, the one owner of
// the subscriptions-api credit client. Any failure reports unknown, so it never blocks work.
func AICreditBalance(aiURL, key string) CreditBalanceFunc {
	if strings.TrimSpace(aiURL) == "" {
		return nil
	}
	hc := reqid.Client(5 * time.Second)
	base := strings.TrimSuffix(aiURL, "/") + "/api/v1/internal/credits/balance?tenant_id="
	return func(ctx context.Context, tenantID uuid.UUID) (int, bool) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+url.QueryEscape(tenantID.String()), nil)
		if err != nil {
			return -1, false
		}
		req.Header.Set("X-API-Key", key)
		resp, err := hc.Do(req)
		if err != nil {
			return -1, false
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return -1, false
		}
		// Studio work uses paid providers (images, video, voice), so it reads paid_balance: on a
		// trial only bought credits count, never the starter grant (owner, 2026-12-03). An older
		// marketflow-ai without the field reads balance.
		var out struct {
			Balance     int  `json:"balance"`
			PaidBalance *int `json:"paid_balance"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			return -1, false
		}
		if out.PaidBalance != nil {
			return *out.PaidBalance, true
		}
		return out.Balance, true
	}
}
