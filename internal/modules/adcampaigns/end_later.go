package adcampaigns

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"sort"
	"strings"
	"time"

	entsql "entgo.io/ent/dialect/sql"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/connectedaccount"
)

// A delete the platform has not done yet (owner, 2026-12-28: "campaigns still fail to delete").
// Meta answers "success" to the delete of some campaigns and keeps them, or asks to wait. The
// owner's wish is kept on the ad account: the campaign leaves the list at once, unless it still
// runs, and the worker asks the platform again with growing pauses until it is really gone. What
// the platform still shows is never called deleted.

// AskPrefix starts the connected account metadata key of a campaign's open delete.
const AskPrefix = "delete_asked:"

// StatusDeleting is a campaign the owner deleted that its platform still shows.
const StatusDeleting = "deleting"

// Ask is an open delete.
type Ask struct {
	Name  string `json:"name,omitempty"`
	By    string `json:"by,omitempty"`
	At    string `json:"at"`
	Tries int    `json:"tries"`
	// NextAt is when the worker asks again; "" once it stopped (askWaits used up).
	NextAt string `json:"next_at,omitempty"`
	Reason string `json:"reason,omitempty"`
	// Paused says the campaign was paused when the delete was refused: found running later, someone
	// switched it on again and the delete is dropped.
	Paused bool `json:"paused,omitempty"`
}

// askWaits are the pauses before each further try, about three days in all.
var askWaits = []time.Duration{2 * time.Minute, 15 * time.Minute, time.Hour, 6 * time.Hour, 24 * time.Hour, 48 * time.Hour}

const (
	maxAsksPerRun = 20              // open deletes tried in one run of the worker
	askBudget     = 2 * time.Minute // for one of them: Meta wants 30 s between two changes
	askTick       = 2 * time.Minute // between two runs
)

// next is the ask after a failed try.
func (a Ask) next(now time.Time, reason string) Ask {
	a.Reason, a.NextAt = clip(reason, 300), ""
	if a.Tries < len(askWaits) {
		wait := askWaits[a.Tries]
		a.NextAt = now.Add(wait + time.Duration(rand.Int64N(int64(wait/10)+1))).UTC().Format(time.RFC3339)
	}
	a.Tries++
	return a
}

func (a Ask) due(now time.Time) bool {
	t, err := time.Parse(time.RFC3339, a.NextAt)
	return err == nil && !now.Before(t)
}

// words say where the delete stands, on the campaign's row.
func (a Ask) words(platform string) string {
	name := platformName(platform)
	if a.NextAt == "" {
		return fmt.Sprintf("%s has not deleted it after %d tries. Open it on %s with the Manage link and delete it there. %s said: %s", name, a.Tries, name, name, a.Reason)
	}
	return "You deleted it. " + name + " still shows it, so MarketFlow asks again by itself. " + name + " said: " + a.Reason
}

// asksOf are an account's open deletes by campaign id.
func asksOf(acc *ent.ConnectedAccount) map[string]Ask {
	out := map[string]Ask{}
	for k, v := range acc.Metadata {
		if !strings.HasPrefix(k, AskPrefix) || v == nil {
			continue
		}
		var a Ask
		if b, err := json.Marshal(v); err == nil && json.Unmarshal(b, &a) == nil && a.At != "" {
			out[strings.TrimPrefix(k, AskPrefix)] = a
		}
	}
	return out
}

// askLater keeps a delete to be tried again and returns whether it will be. again is the worker's
// own try: it uses up one of askWaits. An owner who presses delete again uses up none, and starts
// a stopped one afresh.
func (s *Service) askLater(ctx context.Context, acc *ent.ConnectedAccount, ext string, wish Ask, reason string, again bool) bool {
	now := s.now().UTC()
	a, open := asksOf(s.reload(ctx, acc))[ext]
	switch {
	case !open || a.NextAt == "" && !again:
		wish.At = now.Format(time.RFC3339)
		a = wish.next(now, reason)
	case again:
		a.Paused = a.Paused || wish.Paused
		a = a.next(now, reason)
	default:
		a.Paused, a.Reason = a.Paused || wish.Paused, clip(reason, 300)
	}
	if err := patchMetadata(ctx, s.db, acc.ID, map[string]any{AskPrefix + ext: a}); err != nil {
		s.logger.Warn("open delete not kept", zap.String("campaign", ext), zap.Error(err))
		return false
	}
	return a.NextAt != ""
}

// dropAsk closes a delete: the campaign is gone, or someone wants it to run again.
func (s *Service) dropAsk(ctx context.Context, acc *ent.ConnectedAccount, ext string) {
	if _, ok := asksOf(s.reload(ctx, acc))[ext]; !ok {
		return
	}
	if err := patchMetadata(ctx, s.db, acc.ID, map[string]any{AskPrefix + ext: nil}); err != nil {
		s.logger.Warn("open delete not closed", zap.String("campaign", ext), zap.Error(err))
	}
}

// mayRun says a campaign with this status can spend.
func mayRun(status string) bool {
	return status == StatusActive || status == StatusInReview || status == StatusNotDelivering
}

// markAsked shows a campaign with an open delete as deleting. One that can spend keeps its real
// status.
func markAsked(r *Row, asks map[string]Ask) {
	a, ok := asks[r.ExternalID]
	if !ok || mayRun(r.Status) || r.Status == StatusRemoved {
		return
	}
	r.Status, r.StatusReasons, r.StatusCodes, r.Fixes, r.CanToggle = StatusDeleting, []string{a.words(r.Platform)}, nil, nil, false
}

// RunDeletes finishes open deletes until ctx ends.
func (g *Guard) RunDeletes(ctx context.Context) {
	for {
		slot := g.Svc.now().UTC().Unix() / int64(askTick.Seconds())
		if g.Claim == nil || g.Claim(ctx, fmt.Sprintf("marketflow:ads-finish-deletes:%d", slot), askTick) {
			g.finishDeletes(ctx)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(askTick):
		}
	}
}

// finishDeletes asks the platforms again for the open deletes that are due.
func (g *Guard) finishDeletes(ctx context.Context) {
	s := g.Svc
	accs, err := s.db.ConnectedAccount.Query().
		Where(connectedaccount.StatusNEQ("revoked"), func(q *entsql.Selector) {
			// The prefix is written in: a "?" argument is not turned into Postgres's own form here.
			q.Where(entsql.ExprP(q.C(connectedaccount.FieldMetadata) + "::text LIKE '%\"" + AskPrefix + "%'"))
		}).Order(ent.Asc(connectedaccount.FieldID)).Limit(500).All(ctx)
	if err != nil {
		g.Logger.Warn("open deletes: accounts", zap.Error(err))
		return
	}
	left := maxAsksPerRun
	for _, acc := range accs {
		var due []string
		asks := asksOf(acc)
		for ext, a := range asks {
			if a.due(s.now()) {
				due = append(due, ext)
			}
		}
		src := s.sourceFor(acc)
		if src == nil || len(due) == 0 {
			continue
		}
		sort.Strings(due)
		rctx, cancel := context.WithTimeout(ctx, 40*time.Second)
		live, rerr := s.readAccount(rctx, acc, 30, true)
		cancel()
		running := map[string]bool{}
		for _, r := range live.Rows {
			running[r.ExternalID] = mayRun(r.Status)
		}
		for _, ext := range due {
			if left == 0 || ctx.Err() != nil {
				return
			}
			left--
			g.finishDelete(ctx, acc, src.Platform(), ext, asks[ext], running[ext], rerr)
		}
	}
}

// finishDelete is one more try of an open delete. unread is the error of reading the account, which
// counts as a failed try.
func (g *Guard) finishDelete(ctx context.Context, acc *ent.ConnectedAccount, platform, ext string, a Ask, running bool, unread error) {
	s := g.Svc
	// A long run may meet the next one on another replica: one try of a campaign at a time.
	if g.Claim != nil && !g.Claim(ctx, "marketflow:ads-finish-delete:"+acc.ID.String()+":"+ext, askBudget) {
		return
	}
	if a.Paused && running {
		g.Logger.Info("open delete dropped: the campaign was switched on again", zap.String("campaign", ext))
		s.dropAsk(ctx, acc, ext)
		return
	}
	err := unread
	if err == nil {
		ctx, cancel := context.WithTimeout(ctx, askBudget)
		defer cancel()
		err = s.end(ctx, acc.TenantID, platform, acc.ID.String(), ext, a.Name, a.By, true, true)
	}
	var kept *KeptError
	switch {
	case err == nil:
		g.Logger.Info("campaign deleted on a later try", zap.String("campaign", ext), zap.Int("tries", a.Tries+1))
	case errors.As(err, &kept): // end kept the wish
	default:
		// Not the platform's answer about this campaign (the account needs connecting again, for
		// example): the try still counts, so it ends.
		s.askLater(ctx, acc, ext, a, safeErr(err), true)
	}
}
