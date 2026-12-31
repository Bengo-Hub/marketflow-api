package adcampaigns

import (
	"context"
	"errors"
	"net"
	"strings"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/campaign"
	"github.com/bengobox/marketflow-api/internal/integrations/meta"
	"github.com/bengobox/marketflow-api/internal/modules/campaigns"
	"github.com/bengobox/marketflow-api/internal/platform/metakeys"
	"github.com/bengobox/marketflow-api/internal/platform/metalock"
)

// Audit log events of a campaign ended or deleted from MarketFlow. A refused delete has its own
// event, so the log never says deleted for a campaign that is still on its platform.
const (
	EventEnded         = "ads.campaign_ended"
	EventDeleted       = "ads.campaign_deleted"
	EventDeleteRefused = "ads.campaign_delete_refused"
)

// refusedError says the platform answered and the campaign is still there, with its own reason.
type refusedError struct {
	why      error
	idle     bool   // it is paused there, so it spends nothing
	evidence string // what the platform says about it, for the log
}

func (e *refusedError) Error() string { return e.why.Error() }
func (e *refusedError) Unwrap() error { return e.why }

// KeptError says a campaign is still on its platform after a delete (or end) and what MarketFlow
// did: paused it, and for a delete kept the wish to ask again (end_later.go).
type KeptError struct {
	Platform string
	Status   string // StatusPaused, or "" when the platform gave no answer about it
	Reason   string // the platform's own words
	Asked    bool   // MarketFlow asks the platform again by itself
}

func (e *KeptError) Error() string {
	name := platformName(e.Platform)
	said := name + " said: " + e.Reason
	switch {
	case e.Asked && e.Status == StatusPaused:
		return name + " has not deleted this campaign yet. It is paused, so it spends nothing, and it is off your list. MarketFlow asks again by itself until it is gone. " + said
	case e.Asked:
		return name + " has not deleted this campaign yet. MarketFlow asks again by itself until it is gone. If it is running, pause it now. " + said
	}
	return "This campaign is still on " + name + ". MarketFlow paused it, so it spends nothing. " + said
}

// pacer is a platform that wants a pause between two changes of one campaign (Meta).
type pacer interface {
	Pace(ctx context.Context, acc *ent.ConnectedAccount, externalID string) error
}

// End stops a running campaign for good on its platform (owners and admins only, routed by the
// rbac gate): Google removes it, Meta archives it, TikTok deletes it; with purge every platform
// deletes it. A MarketFlow record that launched it becomes completed (purge removes it), which
// frees its videos for delete forever (creative adBusyStatuses leaves completed out).
//
// The platform goes first and has to prove it: the record is touched only after the campaign is
// gone there. A platform that refuses gets the campaign paused, a refused delete is asked again
// later by the worker, and the caller gets a *KeptError. Every outcome is written to the audit log
// with who asked.
func (s *Service) End(ctx context.Context, tid uuid.UUID, platform, accountID, externalID, name, by string, purge bool) error {
	return s.end(ctx, tid, platform, accountID, externalID, name, by, purge, false)
}

// end is End; again says the worker repeats an open delete.
func (s *Service) end(ctx context.Context, tid uuid.UUID, platform, accountID, externalID, name, by string, purge, again bool) error {
	acc, src, err := s.account(ctx, tid, platform, accountID)
	if err != nil {
		return err
	}
	stop := src.End
	if d, ok := src.(deleter); ok && purge {
		stop = d.Delete
	}
	kept, err := s.endOnPlatform(ctx, tid, acc, src, externalID, stop, purge)
	if kept == nil {
		s.noteLock(ctx, acc, err)
	}
	if err != nil {
		s.logger.Warn("campaign not ended on its platform", zap.String("platform", platform), zap.String("campaign", externalID), zap.Error(err))
		return err
	}
	event := EventEnded
	if purge {
		event = EventDeleted
	}
	payload := map[string]any{"platform": platform, "account_id": acc.ID.String(), "campaign_id": externalID, "name": name, "by": by}
	if kept != nil {
		event = EventDeleteRefused
		if purge {
			kept.Asked = s.askLater(ctx, acc, externalID, Ask{Name: name, By: by, Paused: kept.Status == StatusPaused}, kept.Reason, again)
		}
		payload["asked_to_delete"], payload["now"], payload["reason"], payload["asked_again"] = purge, kept.Status, kept.Reason, kept.Asked
	} else {
		if ended := s.closeRecords(ctx, tid, platform, externalID, by, purge); len(ended) > 0 {
			payload["marketflow_campaigns"] = ended
		}
		s.dropAsk(ctx, acc, externalID)
	}
	if err := s.db.AuditLog.Create().SetTenantID(tid).SetScope("tenant").SetEvent(event).SetActor(orMF(by)).
		SetSubjectType("connected_account").SetSubjectID(acc.ID).SetPayload(payload).Exec(ctx); err != nil {
		s.logger.Warn("campaign end not logged", zap.String("campaign", externalID), zap.Error(err))
	}
	s.dropCache(ctx, acc)
	if kept != nil {
		return kept
	}
	return nil
}

// noteLock keeps what Meta's answer to a change says about Facebook's lock on the ad account.
func (s *Service) noteLock(ctx context.Context, acc *ent.ConnectedAccount, answer error) {
	if acc.AccountType != "meta_ad_account" {
		return
	}
	if err := metalock.Note(ctx, s.db, acc.ID, answer); err != nil {
		s.logger.Warn("Facebook's lock not kept", zap.String("account", acc.ID.String()), zap.Error(err))
	}
}

// endOnPlatform runs the platform's end. A campaign the platform refuses to end is paused. A fault
// that may pass keeps a delete open and leaves any other end as an error to try again.
func (s *Service) endOnPlatform(ctx context.Context, tid uuid.UUID, acc *ent.ConnectedAccount, src Source, externalID string,
	stop func(context.Context, *ent.ConnectedAccount, string) error, purge bool) (*KeptError, error) {
	err := stop(ctx, acc, externalID)
	if err == nil {
		return nil, nil
	}
	kept := &KeptError{Platform: src.Platform(), Status: StatusPaused, Reason: clip(err.Error(), 300)}
	var no *refusedError
	if !errors.As(err, &no) {
		if purge && passing(err) {
			kept.Status = ""
			return kept, nil
		}
		return nil, err
	}
	s.logger.Warn("platform kept a campaign", zap.String("platform", src.Platform()), zap.String("campaign", externalID),
		zap.Bool("delete", purge), zap.Bool("idle", no.idle), zap.String("reason", kept.Reason), zap.String("evidence", no.evidence))
	if no.idle {
		return kept, nil
	}
	perr := error(nil)
	if p, ok := src.(pacer); ok {
		perr = p.Pace(ctx, acc, externalID)
	}
	if perr == nil {
		perr = s.SetActive(ctx, tid, src.Platform(), acc.ID.String(), externalID, false)
	}
	switch {
	case perr == nil:
		return kept, nil
	case purge:
		s.logger.Warn("kept campaign not paused", zap.String("campaign", externalID), zap.Error(perr))
		kept.Status = ""
		return kept, nil
	}
	return nil, err // nothing worked: the platform's first answer says why
}

// passing says the same request may work later: no answer, a server fault or a limit.
func passing(err error) bool {
	var (
		ge *meta.GraphError
		ne net.Error
	)
	switch {
	case errors.Is(err, meta.ErrTooSoon), errors.Is(err, meta.ErrUnproved), errors.Is(err, context.DeadlineExceeded):
		return true
	case errors.As(err, &ge):
		return meta.Transient(err)
	}
	return errors.As(err, &ne)
}

// closeRecords completes MarketFlow's records of a campaign that is gone from its platform, or
// removes them with purge, and returns their ids.
func (s *Service) closeRecords(ctx context.Context, tid uuid.UUID, platform, externalID, by string, purge bool) []string {
	now := time.Now().UTC()
	mark, err := metakeys.Set(map[string]any{"ended_at": now.Format(time.RFC3339), "ended_by": by})
	if err != nil {
		return nil
	}
	locals, _ := s.db.Campaign.Query().Where(campaign.TenantID(tid), campaign.PlatformEQ(platform)).Limit(500).All(ctx)
	var ended []string
	for _, c := range locals {
		if externalIDOf(c) != externalID {
			continue
		}
		if purge {
			if err := campaigns.PurgeRecord(ctx, s.db, tid, c.ID); err != nil {
				s.logger.Warn("deleted campaign record not removed", zap.String("campaign", c.ID.String()), zap.Error(err))
				continue
			}
			ended = append(ended, c.ID.String())
			continue
		}
		if err := s.db.Campaign.UpdateOneID(c.ID).SetStatus(StatusCompleted).SetEndDate(now).Modify(mark).Exec(ctx); err != nil {
			s.logger.Warn("ended campaign record not updated", zap.String("campaign", c.ID.String()), zap.Error(err))
			continue
		}
		ended = append(ended, c.ID.String())
	}
	return ended
}

func clip(s string, n int) string {
	s = strings.TrimSpace(s)
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}

// metaRefusal turns "Meta answered and the campaign is still there" into a refusal.
func metaRefusal(err error) error {
	var still *meta.StillThereError
	if errors.As(err, &still) {
		return &refusedError{why: err, idle: !still.Running(), evidence: still.Evidence}
	}
	return err
}

// checkGone settles an end on Google or TikTok: status reads the campaign's state there and gone
// is the state of a removed one. Without an answer the error stays as it is, to be tried again.
func checkGone(end error, gone string, status func() (string, error)) error {
	st, err := status()
	idle := st == "PAUSED" || st == "DISABLE"
	switch {
	case err != nil:
		return end // nil when the platform accepted it and only the check failed
	case st == gone:
		return nil
	case end != nil:
		return &refusedError{why: end, idle: idle}
	}
	return &refusedError{why: errors.New("the request was accepted but the campaign is still there as " + strings.ToLower(st)), idle: idle}
}
