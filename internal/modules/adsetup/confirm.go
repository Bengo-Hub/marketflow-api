package adsetup

import (
	"context"
	"encoding/json"
	"net/http"
	"regexp"
	"time"

	"entgo.io/ent/dialect/sql"
	"entgo.io/ent/dialect/sql/sqljson"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/campaign"
	"github.com/bengobox/marketflow-api/internal/httpapi"
	"github.com/bengobox/marketflow-api/internal/integrations/meta"
	"github.com/bengobox/marketflow-api/internal/modules/adsmanager"
	"github.com/bengobox/marketflow-api/internal/modules/googleads"
	"github.com/bengobox/marketflow-api/internal/platform/metalock"
)

// Points no platform lets MarketFlow read (owner, 2026-12-30: "is there no way of marketflow
// confirming the good to know recommendations once done?"). Three ways, the surest first: what Meta
// took earlier (a WhatsApp ad proves the number), a test ad Meta checks and never makes, and the
// owner's own word.

// Keys on the connected account's metadata.
const (
	metaTicked     = "setup_confirmed"         // check key to when the owner ticked it
	metaLockTested = "facebook_lock_tested_at" // Facebook passed the test ad
	metaLockTry    = "facebook_lock_try_at"    // the test was last sent
)

const (
	// lockTestEvery keeps an owner who presses Check again from sending test after test to an account
	// Facebook already looks at closely.
	lockTestEvery = 10 * time.Minute
	// lockLookEvery is the least time between Facebook's last refusal or test and MarketFlow's own
	// next question: once a day, with room for the set-up run not to come at the same minute.
	lockLookEvery = 20 * time.Hour
)

func stampOf(a *ent.ConnectedAccount, key string) time.Time {
	s, _ := a.Metadata[key].(string)
	t, _ := time.Parse(time.RFC3339, s)
	return t
}

// lockTestedAt is when Facebook last passed a test ad, zero when it never did.
func lockTestedAt(a *ent.ConnectedAccount) time.Time { return stampOf(a, metaLockTested) }

// launches are what the business's latest boosts prove, the newest first.
func (h *Handler) launches(ctx context.Context, tid uuid.UUID) []adsmanager.LaunchProof {
	rows, err := h.DB.Campaign.Query().Where(campaign.TenantIDEQ(tid), campaign.PlatformEQ("meta"), func(s *sql.Selector) {
		s.Where(sqljson.HasKey(campaign.FieldMetadata, sqljson.Path("launch")))
	}).Order(ent.Desc(campaign.FieldCreatedAt)).Limit(20).All(ctx)
	if err != nil {
		h.Logger.Warn("ads set-up: earlier boosts", zap.Error(err))
		return nil
	}
	out := make([]adsmanager.LaunchProof, len(rows))
	for i, c := range rows {
		out[i] = adsmanager.ProofOf(c)
	}
	return out
}

// testLock asks Facebook for an owner who pressed Check again, when it refused this account's last
// change until its owner confirms who they are. It answers the account as it stands afterwards.
func (h *Handler) testLock(ctx context.Context, a *ent.ConnectedAccount) *ent.ConnectedAccount {
	now := time.Now()
	at, locked := metalock.Since(a, now)
	if !locked || lockTestedAt(a).After(at) || now.Sub(stampOf(a, metaLockTry)) < lockTestEvery {
		return a
	}
	return h.askAboutLock(ctx, a, at, true)
}

// lookAtLock is MarketFlow's own question once a day, for as many days after Facebook's last refusal as
// the settings say: the hold often ends by itself, and nothing tells the owner (2026-12-31, an ad that
// could have run waited until somebody looked). It reports whether to come back in a day.
func (h *Handler) lookAtLock(ctx context.Context, a *ent.ConnectedAccount, days int) bool {
	now := time.Now()
	at, locked := metalock.Since(a, now)
	tested, last := lockTestedAt(a), at
	if t := stampOf(a, metaLockTry); t.After(last) {
		last = t
	}
	switch {
	case !locked || tested.After(at) || now.Sub(at) > time.Duration(days)*24*time.Hour:
		return false
	case at.Sub(tested) < 7*24*time.Hour:
		return false // Facebook passed a test and refused the real ad after it: the test does not see this hold
	case now.Sub(last) < lockLookEvery:
		return true
	}
	return !lockTestedAt(h.askAboutLock(ctx, a, at, false)).After(at)
}

// askAboutLock asks Facebook whether it would take an ad now, with the parts of a boost that is already
// there. No ad is made. at is the refusal it is about. A refusal counts as a new one only when the owner
// asked: MarketFlow's own question must not keep itself going.
func (h *Handler) askAboutLock(ctx context.Context, a *ent.ConnectedAccount, at time.Time, byOwner bool) *ent.ConnectedAccount {
	now := time.Now()
	if a.AccountType != typeMeta || h.Meta == nil {
		return a
	}
	tok, err := h.token(ctx, a)
	if err != nil || tok == "" {
		return a
	}
	for _, l := range h.launches(ctx, a.TenantID) {
		if l.AdAccount != a.ID.String() || l.AdSet == "" || l.Creative == "" {
			continue
		}
		tctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		err := h.Meta.TestAd(tctx, tok, a.ExternalID, l.AdSet, l.Creative)
		cancel()
		patch := map[string]any{metaLockTry: now.UTC().Format(time.RFC3339)}
		switch {
		case err == nil:
			held, err := adsmanager.HoldLifted(ctx, h.DB, a, now)
			if err != nil { // left without the stamp, so the next look does it
				h.Logger.Warn("ads set-up: the ads that waited for Facebook not marked", zap.String("account", a.ID.String()), zap.Error(err))
				break
			}
			patch[metaLockTested] = time.Now().UTC().Format(time.RFC3339)
			for _, f := range held {
				if f.At = at; h.OnLifted != nil {
					h.OnLifted(ctx, f)
				}
			}
		case meta.NeedsPerson(err):
			if !byOwner {
				break
			}
			if err := metalock.Set(ctx, h.DB, a.ID); err != nil {
				h.Logger.Warn("ads set-up: lock not kept", zap.Error(err))
			}
		default:
			h.Logger.Info("ads set-up: Facebook's test says nothing about the lock", zap.String("account", a.ID.String()), zap.String("answer", safeErr(err)))
		}
		if err := googleads.PatchMetadata(ctx, h.DB, a.ID, patch); err != nil {
			h.Logger.Warn("ads set-up: test not kept", zap.Error(err))
		}
		if fresh, err := h.DB.ConnectedAccount.Get(ctx, a.ID); err == nil {
			return fresh
		}
		return a
	}
	return a
}

// confirmed are the points the owner ticked, with when.
func confirmed(a *ent.ConnectedAccount) map[string]string {
	out := map[string]string{}
	m, _ := a.Metadata[metaTicked].(map[string]any)
	for k, v := range m {
		if s, ok := v.(string); ok {
			out[k] = s
		}
	}
	return out
}

var checkKey = regexp.MustCompile(`^(google|meta|tiktok)\.[a-z_]{2,40}(:[A-Za-z0-9_]{1,40})?$`)

// Confirm handles POST /api/v1/ads-setup/{id}/confirm {"item", "done"}: the owner says a point nobody
// can read for them is done, or takes that back.
// @Summary Tick an ad account point as done
// @Tags Ads
// @Accept json
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param id path string true "Connected account id"
// @Param body body map[string]interface{} true "item (the check's key), done (true or false)"
// @Success 200 {object} adsetup.Checklist
// @Security bearerAuth
// @Router /ads-setup/{id}/confirm [post]
func (h *Handler) Confirm(w http.ResponseWriter, r *http.Request) {
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(75 * time.Second))
	tid, a, ok := h.load(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	if !h.canManage(ctx, tid) {
		httpapi.Error(w, http.StatusForbidden, "forbidden", "only the account owner or an admin can change this", nil)
		return
	}
	var in struct {
		Item string `json:"item"`
		Done bool   `json:"done"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&in); err != nil || !checkKey.MatchString(in.Item) {
		httpapi.Error(w, http.StatusBadRequest, "invalid_body", "item and done are needed", nil)
		return
	}
	ticks := confirmed(a)
	if in.Done {
		ticks[in.Item] = time.Now().UTC().Format(time.RFC3339)
	} else {
		delete(ticks, in.Item)
	}
	if len(ticks) > 100 {
		httpapi.Error(w, http.StatusBadRequest, "too_many", "too many points are ticked", nil)
		return
	}
	h.mu.Lock()
	c, hit := h.cache[a.ID]
	h.mu.Unlock()
	hit = hit && !a.UpdatedAt.After(c.at)
	if err := googleads.PatchMetadata(ctx, h.DB, a.ID, map[string]any{metaTicked: ticks}); err != nil {
		h.fail(w, err)
		return
	}
	a, err := h.DB.ConnectedAccount.Get(ctx, a.ID)
	if err != nil {
		h.fail(w, err)
		return
	}
	cfg := LoadConfig(ctx, h.DB, tid)
	list := c.list
	if hit {
		// Only the tick changed the row, so the reading of the account still stands.
		h.mu.Lock()
		h.cache[a.ID] = cached{at: time.Now(), list: list}
		h.mu.Unlock()
		list.CanFix = true
	} else if list, err = h.check(ctx, tid, a, cfg); err != nil {
		h.fail(w, err)
		return
	}
	h.answer(w, r, a, cfg, list)
}
