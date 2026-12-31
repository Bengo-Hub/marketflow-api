package worker

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/connectedaccount"
	"github.com/bengobox/marketflow-api/internal/integrations/tiktok"
	"github.com/bengobox/marketflow-api/internal/platform/adaccounts"
	"github.com/bengobox/marketflow-api/internal/platform/adconversions"
)

// TikTok's Events API (2026-12-25): a lead, meeting or sale from a TikTok ad goes to the pixel of
// the business's TikTok ad account (the one ads run on, adaccounts.Pick), under the event name
// ads.tiktok.events gives it. It uses the ad account's own token, so nothing extra is set up: an ad
// account with no pixel, or a business that switched the event off, sends nothing.

// dispatchTikTokEvent sends one conversion to TikTok; it does nothing for a lead that did not come
// from TikTok.
func (h *ConversionsHandler) dispatchTikTokEvent(ctx context.Context, ev *ConversionEvent) error {
	if !adconversions.FromTikTok(*ev) {
		return nil
	}
	tid, err := uuid.Parse(ev.TenantID)
	if err != nil {
		return nil
	}
	name := adconversions.TikTokEvent(ctx, h.db, tid, ev.EventName)
	if name == "" {
		return nil
	}
	acc, err := h.tiktokAdAccount(ctx, tid)
	if err != nil || acc == nil {
		return err
	}
	if acc.TokenCiphertext == "" || h.keys == nil {
		return fmt.Errorf("the TikTok ad account %s needs connecting again", acc.ExternalID)
	}
	tok, err := h.keys.Decrypt(ctx, acc.TokenCiphertext)
	if err != nil || tok == "" {
		return fmt.Errorf("the TikTok ad account token could not be read")
	}
	c := h.tiktokClient()
	px, err := c.Pixels(ctx, tok, acc.ExternalID)
	if err != nil {
		return fmt.Errorf("tiktok pixels: %w", err)
	}
	pixel := tiktok.ChoosePixel(px)
	if pixel.Code == "" {
		h.logger.Info("tiktok event skipped: the ad account has no pixel", zap.String("tenant", ev.TenantID))
		return nil
	}
	e := tiktokWebEvent(ev, pixel.Code, name)
	e.URL = h.pageURL(ev)
	if err := c.TrackEvent(ctx, tok, e); err != nil {
		return fmt.Errorf("tiktok event %s: %w", name, err)
	}
	h.logger.Info("tiktok event sent", zap.String("tenant", ev.TenantID), zap.String("event", name))
	return nil
}

// tiktokWebEvent is the Events API row for a conversion: hashed email and phone (TikTok wants
// SHA-256, as Meta does), the click id, and the conversion id so a retry counts once.
func tiktokWebEvent(ev *ConversionEvent, pixelCode, name string) tiktok.WebEvent {
	e := tiktok.WebEvent{PixelCode: pixelCode, Event: name, EventID: ev.ConversionID, Ttclid: ev.Ttclid, Ttp: ev.Ttp,
		At: conversionTime(ev.OccurredAt), UserAgent: ev.UserAgent, Value: ev.Value, Currency: ev.Currency}
	if ev.Email != "" {
		e.Email = hashLower(ev.Email)
	}
	if ev.Phone != "" {
		e.Phone = hashE164(ev.Phone)
	}
	if ev.ClientUserID != "" {
		e.ExternalID = hashLower(ev.ClientUserID)
	}
	return e
}

// hashE164 hashes a phone the way TikTok matches it: E.164 with its plus sign (Meta wants the
// digits alone, hashDigits). A number without digits hashes as empty.
func hashE164(s string) string {
	var b strings.Builder
	for _, c := range s {
		if c >= '0' && c <= '9' {
			b.WriteRune(c)
		}
	}
	if b.Len() == 0 {
		return ""
	}
	sum := sha256.Sum256([]byte("+" + b.String()))
	return hex.EncodeToString(sum[:])
}

// tiktokAdAccount is the business's TikTok ad account that ads run on, nil when it has none.
func (h *ConversionsHandler) tiktokAdAccount(ctx context.Context, tid uuid.UUID) (*ent.ConnectedAccount, error) {
	accs, err := h.db.ConnectedAccount.Query().
		Where(connectedaccount.TenantID(tid), connectedaccount.AccountTypeEQ(adaccounts.TypeOf[adaccounts.TikTok]),
			connectedaccount.StatusEQ("active")).
		All(ctx)
	if err != nil || len(accs) == 0 {
		return nil, err
	}
	var meta map[string]any
	if t, err := h.db.Tenant.Get(ctx, tid); err == nil {
		meta = t.Metadata
	}
	return adaccounts.Read(meta).Pick(adaccounts.TikTok, accs, ""), nil
}

func (h *ConversionsHandler) tiktokClient() *tiktok.Client {
	c := tiktok.NewClient()
	if h.tiktokBase != "" {
		c = c.WithBase(strings.TrimRight(h.tiktokBase, "/"), h.httpClient())
	}
	return c
}
