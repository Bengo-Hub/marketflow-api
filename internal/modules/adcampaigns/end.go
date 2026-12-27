package adcampaigns

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/campaign"
	"github.com/bengobox/marketflow-api/internal/integrations/meta"
	"github.com/bengobox/marketflow-api/internal/modules/campaigns"
)

// Audit log events of a campaign ended or deleted from MarketFlow. A refused delete has its own
// event, so the log never says deleted for a campaign that is still on its platform.
const (
	EventEnded         = "ads.campaign_ended"
	EventDeleted       = "ads.campaign_deleted"
	EventDeleteRefused = "ads.campaign_delete_refused"
)

// refusedError says the platform answered and the campaign is still there, with its own reason.
type refusedError struct{ why error }

func (e *refusedError) Error() string { return e.why.Error() }
func (e *refusedError) Unwrap() error { return e.why }

// KeptError says the platform refused to delete (or end) a campaign and what MarketFlow did
// instead, so it can spend nothing more: archived it (Meta only) or paused it.
type KeptError struct {
	Platform string
	Status   string // StatusArchived or StatusPaused
	Reason   string // the platform's own words
}

// StatusArchived is a campaign Meta archived: it cannot run again and leaves the lists.
const StatusArchived = "archived"

func (e *KeptError) Error() string {
	name := platformName(e.Platform)
	if e.Status == StatusArchived {
		return name + " did not delete this campaign, so MarketFlow archived it there: it cannot run again and it is out of your lists. " + name + " said: " + e.Reason
	}
	return "This campaign is still on " + name + ". MarketFlow paused it, so it spends nothing. " + name + " said: " + e.Reason
}

// End stops a running campaign for good on its platform (owners and admins only, routed by the
// rbac gate): Google removes it, Meta archives it, TikTok deletes it; with purge every platform
// deletes it. A MarketFlow record that launched it becomes completed (purge removes it), which
// frees its videos for delete forever (creative adBusyStatuses leaves completed out).
//
// The platform goes first and has to prove it: the record is touched only after the campaign is
// gone there. A platform that refuses gets the next best stop (archive on Meta, else pause) and
// the caller a *KeptError. Every outcome is written to the audit log with who asked.
func (s *Service) End(ctx context.Context, tid uuid.UUID, platform, accountID, externalID, name, by string, purge bool) error {
	acc, src, err := s.account(ctx, tid, platform, accountID)
	if err != nil {
		return err
	}
	end := src.End
	d, canDelete := src.(deleter)
	if canDelete && purge {
		end = d.Delete
	}
	kept, err := s.endOnPlatform(ctx, tid, acc, src, externalID, end, canDelete && purge)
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
		payload["asked_to_delete"], payload["now"], payload["reason"] = purge, kept.Status, kept.Reason
		s.logger.Warn("platform refused to delete a campaign", zap.String("platform", platform), zap.String("campaign", externalID),
			zap.String("now", kept.Status), zap.String("reason", kept.Reason))
	}
	if kept == nil || kept.Status == StatusArchived {
		if ended := s.closeRecords(ctx, tid, platform, externalID, by, purge); len(ended) > 0 {
			payload["marketflow_campaigns"] = ended
		}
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

// endOnPlatform runs the platform's end. When the platform refuses it, the campaign is still
// stopped: archived where the platform can (Meta), else paused.
func (s *Service) endOnPlatform(ctx context.Context, tid uuid.UUID, acc *ent.ConnectedAccount, src Source, externalID string,
	end func(context.Context, *ent.ConnectedAccount, string) error, archive bool) (*KeptError, error) {
	err := end(ctx, acc, externalID)
	var no *refusedError
	if err == nil || !errors.As(err, &no) {
		return nil, err
	}
	kept := &KeptError{Platform: src.Platform(), Status: StatusArchived, Reason: clip(no.Error(), 300)}
	if archive && src.End(ctx, acc, externalID) == nil {
		return kept, nil
	}
	if perr := s.SetActive(ctx, tid, src.Platform(), acc.ID.String(), externalID, false); perr != nil {
		return nil, err // nothing worked: the platform's first answer says why
	}
	kept.Status = StatusPaused
	return kept, nil
}

// closeRecords completes MarketFlow's records of a campaign that is gone from its platform, or
// removes them with purge, and returns their ids.
func (s *Service) closeRecords(ctx context.Context, tid uuid.UUID, platform, externalID, by string, purge bool) []string {
	now := time.Now().UTC()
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
		m := map[string]any{}
		for k, v := range c.Metadata {
			m[k] = v
		}
		m["ended_at"], m["ended_by"] = now.Format(time.RFC3339), by
		if err := s.db.Campaign.UpdateOneID(c.ID).SetStatus(StatusCompleted).SetMetadata(m).SetEndDate(now).Exec(ctx); err != nil {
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
		return &refusedError{why: err}
	}
	return err
}

// checkGone settles an end on Google or TikTok: status reads the campaign's state there and gone
// is the state of a removed one. Without an answer the error stays as it is, to be tried again.
func checkGone(end error, gone string, status func() (string, error)) error {
	st, err := status()
	switch {
	case err != nil:
		return end // nil when the platform accepted it and only the check failed
	case st == gone:
		return nil
	case end != nil:
		return &refusedError{why: end}
	}
	return &refusedError{why: errors.New("the request was accepted but the campaign is still there as " + strings.ToLower(st))}
}
