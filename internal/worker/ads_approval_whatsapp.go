package worker

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/modules/adsetup"
	"github.com/bengobox/marketflow-api/internal/modules/creative"
)

// Google Ads approvals by WhatsApp reply (plan section N, owner 2026-12-01). The Monday summary
// lists the changes that wait for the owner, each with a code ("Reply YES G7K2Q"); the code is
// single use, lasts adCodeTTL and names one change of one business. A reply from a verified number
// of a user with an approving role in that business (eligibleTenants) approves it through the same
// path as the campaign page (adsetup.Handler.Decide), budget raises held at the Run ads cap.
// marketflow-ai's own approval codes are untouched: a message that is not one of these codes goes
// on to the assistant as before.

// adCodeTTL is how long a code in a summary can be used.
const adCodeTTL = 7 * 24 * time.Hour

// adCodeAlphabet leaves out letters and digits that read alike (0 O 1 I L).
const adCodeAlphabet = "ABCDEFGHJKMNPQRSTUVWXYZ23456789"

var adCodeRE = regexp.MustCompile(`(?i)^\s*(?:yes|ndio|approve)\s+(G[A-Z0-9]{5})\s*[.!]?\s*$`)

// adCode is one code's binding.
type adCode struct {
	Tenant string `json:"tenant"`
	Change string `json:"change"`
}

func adCodeKey(code string) string { return "mf:wa:adrec:" + strings.ToUpper(code) }

// newAdCode makes a code and binds it to a change (SetNX, so two codes never collide).
func newAdCode(ctx context.Context, rdb *redis.Client, tenantID uuid.UUID, changeID string) (string, error) {
	if rdb == nil {
		return "", errors.New("no redis")
	}
	val, _ := json.Marshal(adCode{Tenant: tenantID.String(), Change: changeID})
	for range 5 {
		b := make([]byte, 5)
		if _, err := rand.Read(b); err != nil {
			return "", err
		}
		code := "G"
		for _, x := range b {
			code += string(adCodeAlphabet[int(x)%len(adCodeAlphabet)])
		}
		ok, err := rdb.SetNX(ctx, adCodeKey(code), val, adCodeTTL).Result()
		if err != nil {
			return "", err
		}
		if ok {
			return code, nil
		}
	}
	return "", errors.New("no free code")
}

// AdDecider approves one change of a business for a person (adsetup.Handler.Decide).
type AdDecider func(ctx context.Context, tenantID, changeID uuid.UUID, who string) (adsetup.Change, error)

// WithAdApprovals lets the assistant take "YES <code>" replies to the Monday summary. decide may
// return an error until the optimiser's handler is ready.
func (h *WhatsAppAssistantHandler) WithAdApprovals(decide AdDecider) *WhatsAppAssistantHandler {
	h.adDecide = decide
	return h
}

// adApprovalReply handles a "YES <code>" reply; handled is false for any other message.
func (h *WhatsAppAssistantHandler) adApprovalReply(ctx context.Context, in waInbound, sender string, tenants []assistantTenant) (bool, error) {
	if h.adDecide == nil || h.rdb == nil {
		return false, nil
	}
	m := adCodeRE.FindStringSubmatch(in.Text)
	if m == nil {
		return false, nil
	}
	code := strings.ToUpper(m[1])
	raw, err := h.rdb.Get(ctx, adCodeKey(code)).Bytes()
	if errors.Is(err, redis.Nil) {
		// Not ours (maybe marketflow-ai's) or used up: the assistant answers it.
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var b adCode
	if json.Unmarshal(raw, &b) != nil {
		return false, nil
	}
	var t *assistantTenant
	for i := range tenants {
		if tenants[i].ID.String() == b.Tenant {
			t = &tenants[i]
		}
	}
	if t == nil {
		return true, h.reply(ctx, in, "That code is for a business you cannot approve for. Ask its owner or an admin.")
	}
	// Single use: whoever deletes the key first approves.
	if n, err := h.rdb.Del(ctx, adCodeKey(code)).Result(); err != nil || n == 0 {
		return true, h.reply(ctx, in, "That code was already used.")
	}
	tid, _ := uuid.Parse(b.Tenant)
	cid, err := uuid.Parse(b.Change)
	if err != nil {
		return true, nil
	}
	dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
	defer cancel()
	c, err := h.adDecide(dctx, tid, cid, "WhatsApp "+sender)
	if err != nil {
		h.logger.Warn("whatsapp ad approval refused", zap.String("tenant", b.Tenant), zap.Error(err))
		return true, h.reply(ctx, in, adApprovalRefusal(t.Name, err))
	}
	text := fmt.Sprintf("Approved for %s: %s.", t.Name, c.Title)
	if len(c.Points) > 0 {
		text += "\n" + strings.Join(c.Points, "\n")
	}
	if c.CanUndo || c.Status == adsetup.ChangeApplied {
		text += "\nYou can undo it on the campaign page in MarketFlow."
	}
	return true, h.reply(ctx, in, text)
}

// adApprovalRefusal says why an approval did not go through.
func adApprovalRefusal(business string, err error) string {
	var ce *adsetup.CapError
	if errors.As(err, &ce) {
		return "Not approved for " + business + ": " + ce.Error()
	}
	return "Not approved for " + business + ": Google or MarketFlow could not do it now (" + clipText(err.Error(), 160) +
		"). Open the campaign page in MarketFlow to try again."
}

func clipText(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "..."
	}
	return s
}

// adsWeekParams are mf_google_ads_week_v1_btn's parameters: the business, the changes applied,
// the changes waiting and the optimisation score ("87.5%", or words when Google gave none).
func adsWeekParams(business string, a adsetup.AdsWeek) []string {
	score := "not reported by Google this week"
	if a.Score != nil {
		score = fmt.Sprintf("%.1f%%", a.Score.Latest*100)
	}
	if strings.TrimSpace(business) == "" {
		business = "your business"
	}
	return []string{clipText(strings.Join(strings.Fields(business), " "), 60), fmt.Sprint(len(a.Applied)), fmt.Sprint(len(a.Waiting)), score}
}

// adsWhatsApp is the WhatsApp copy of the summary's Google Ads part, with a code per waiting
// change (at most five) inside the person's 24-hour window. Outside it the
// mf_google_ads_week_v1_btn template goes once Meta approved it: the counts and the score with a
// button to the campaigns page, no codes (a code in a utility template reads as a sign-in code).
func (w *WeeklyReport) adsWhatsApp(ctx context.Context, t *ent.Tenant, a adsetup.AdsWeek, weekKey string) waNotice {
	var b strings.Builder
	fmt.Fprintf(&b, "Google Ads at %s this week.", t.Name)
	if s := a.ScoreLine(); s != "" {
		b.WriteString("\n" + s + ".")
	}
	if n := len(a.Applied); n > 0 {
		fmt.Fprintf(&b, "\nMarketFlow applied %d improvement%s (Undo on the campaign page).", n, plural(n))
	}
	if len(a.Waiting) > 0 {
		b.WriteString("\n\nWaiting for you:")
		for i, c := range a.Waiting {
			if i == 5 {
				fmt.Fprintf(&b, "\nand %d more on the campaign page.", len(a.Waiting)-5)
				break
			}
			fmt.Fprintf(&b, "\n%d. %s", i+1, adsetup.WaitingLine(c))
			if code, err := newAdCode(ctx, w.rdb, t.ID, c.ID); err == nil {
				fmt.Fprintf(&b, "\nReply YES %s to approve.", code)
			}
		}
	}
	return waNotice{Text: b.String(), Button: "Open campaigns", Link: w.appURL + "/" + t.Slug + "/campaigns",
		Kind: creative.TemplateAdsWeek, Params: adsWeekParams(t.Name, a), URLSuffix: t.Slug + "/campaigns",
		KeyPrefix: "weekly-ads-wa-" + t.ID.String() + "-" + weekKey}
}
