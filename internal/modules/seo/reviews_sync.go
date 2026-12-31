package seo

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/integrations/gbp"
	"github.com/bengobox/marketflow-api/internal/modules/googleads"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
)

// KeyAutoReply is the tenant setting that lets Vera send 4 and 5 star replies by herself ("on");
// anything else keeps every reply for a person. The plan feature FeatureReviewAutoreply must allow it too.
const KeyAutoReply = "seo.reviews.auto_reply"

// Sync limits per tenant and run.
const (
	reviewPages     = 10
	draftsPerRun    = 20
	firstLookback   = 90 * 24 * time.Hour
	metaSyncedAt    = "reviews_synced_at"
	autoReplyFloor  = 4 // 4 and 5 stars may go by themselves
	followUpCeiling = 3 // 1 to 3 stars open a follow-up
)

// ErrWaitingGoogle stops a run: Google has not granted the platform Business Profile access, so
// no other tenant would get an answer either. It is never retried within the day.
var ErrWaitingGoogle = errors.New("waiting for Google Business Profile API access")

// FollowUps opens a follow-up task (tasks.Service.Create through a small adapter).
type FollowUps func(ctx context.Context, tid uuid.UUID, entityType string, entityID uuid.UUID, title, description string) (uuid.UUID, error)

// Reviews reads new Google reviews and handles their replies.
type Reviews struct {
	DB         *ent.Client
	GBP        GBP
	Drafter    Drafter
	FollowUp   FollowUps
	HasFeature func(ctx context.Context, tenantID, feature string) bool
	Logger     *zap.Logger
	Now        func() time.Time
}

// SyncResult counts one tenant's run.
type SyncResult struct {
	New, Updated, Drafted, AutoSent, FollowUps int
	// Refreshed and Removed count the whole read (reviews_reread.go).
	Refreshed, Removed int
}

func (s *Reviews) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Reviews) has(ctx context.Context, tid uuid.UUID, code string) bool {
	return s.HasFeature == nil || s.HasFeature(ctx, tid.String(), code)
}

// SyncTenant reads the reviews changed since the last run for one linked profile, and every
// fullReadEvery the whole list, so nothing older than Google's 30 days is kept (reviews_reread.go).
func (s *Reviews) SyncTenant(ctx context.Context, acc *ent.ConnectedAccount) (SyncResult, error) {
	var res SyncResult
	tid := acc.TenantID
	started := s.now().UTC()
	since := started.Add(-firstLookback)
	if v, _ := acc.Metadata[metaSyncedAt].(string); v != "" {
		if t, err := time.Parse(time.RFC3339, v); err == nil {
			since = t
		}
	}
	replies := s.has(ctx, tid, FeatureReviewAutoreply)
	auto := replies && strings.EqualFold(strings.TrimSpace(svcconfig.TenantValue(ctx, s.DB, tid, KeyAutoReply)), "on")
	full := fullReadDue(acc, started)
	from, pages := since, reviewPages
	if full {
		from, pages = time.Time{}, fullReadPages
	}
	seen, total, complete := map[string]bool{}, 0, false
	token := ""
	for page := 0; page < pages; page++ {
		p, err := s.GBP.Reviews(ctx, tid.String(), from, token)
		if gbp.NotApproved(err) {
			return res, ErrWaitingGoogle
		}
		if err != nil {
			return res, err
		}
		total = max(total, p.Total)
		for _, rv := range p.Reviews {
			seen[ReviewFingerprint(rv.ID)] = true
			if rv.UpdateTime.Before(since) {
				s.refresh(ctx, tid, rv, &res)
				continue
			}
			s.handle(ctx, tid, rv, replies, auto, &res)
		}
		if token = p.NextPageToken; token == "" {
			complete = true
			break
		}
	}
	done := map[string]any{metaSyncedAt: started.Format(time.RFC3339)}
	if full && complete {
		// A read that failed here, or reviews waiting for their second look, keep the whole read due.
		if waiting, err := s.removeMissing(ctx, tid, seen, total, started, &res); err != nil {
			s.warn("reviews gone from Google not checked", tid, err)
		} else if !waiting {
			done[metaFullReadAt] = started.Format(time.RFC3339)
		}
	} else if full {
		s.warn("the whole review list is longer than one run reads", tid, nil)
	}
	// The read can take a minute, and a token renewal or a new location may be saved meanwhile.
	return res, googleads.PatchMetadata(ctx, s.DB, acc.ID, done)
}

// handle stores one review, drafts its reply, sends it when allowed and opens a follow-up for a
// low rating. A failure on one review is logged; the others go on.
func (s *Reviews) handle(ctx context.Context, tid uuid.UUID, rv gbp.Review, replies, auto bool, res *SyncResult) {
	row, isNew, err := saveReview(ctx, s.DB, tid, rv)
	if err != nil {
		s.warn("review not saved", tid, err)
		return
	}
	if isNew {
		res.New++
	} else {
		res.Updated++
	}
	if rv.Stars <= followUpCeiling && metaString(row, metaFollowUpID) == "" && replyOf(row).Status != ReplyOnGoogle {
		if row, err = s.openFollowUp(ctx, row, rv); err != nil {
			s.warn("review follow-up not opened", tid, err)
		} else {
			res.FollowUps++
		}
	}
	if !replies || replyOf(row).Status != ReplyNone || res.Drafted >= draftsPerRun || s.Drafter == nil {
		return
	}
	text, err := s.Drafter.Draft(ctx, tid, rv)
	if err != nil {
		s.warn("review reply not drafted", tid, err)
		return
	}
	st := ReplyState{Status: ReplyDraft, Draft: text, Drafted: s.now().UTC().Format(time.RFC3339)}
	if row, err = setReply(ctx, row, st); err != nil {
		s.warn("review draft not saved", tid, err)
		return
	}
	res.Drafted++
	if auto && rv.Stars >= autoReplyFloor {
		if _, err := s.Send(ctx, row, text, "vera"); err == nil {
			res.AutoSent++
		}
	}
}

// Send posts the reply to Google and records the outcome. A refusal is kept on the row
// with its reason so a person can send again; gbp_not_approved is returned as ErrWaitingGoogle.
func (s *Reviews) Send(ctx context.Context, row *ent.Testimonial, text, by string) (*ent.Testimonial, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return row, errors.New("the reply is empty")
	}
	text = clipRunes(text, maxReply)
	st := replyOf(row)
	err := s.GBP.ReplyTo(ctx, row.TenantID.String(), metaString(row, metaReviewID), text)
	if err != nil {
		st.Status, st.Error, st.Draft = ReplyFailed, sendError(err), text
		if saved, serr := setReply(ctx, row, st); serr == nil {
			row = saved
		}
		if gbp.NotApproved(err) {
			return row, ErrWaitingGoogle
		}
		return row, err
	}
	st = ReplyState{Status: ReplySent, Text: text, SentAt: s.now().UTC().Format(time.RFC3339), SentBy: by, Drafted: st.Drafted}
	return setReply(ctx, row, st)
}

func sendError(err error) string {
	switch {
	case gbp.NotApproved(err):
		return "Waiting for Google access; the reply is kept and can be sent once Google approves."
	case gbp.NotConnected(err):
		return "Your Business Profile connection needs attention: connect it again or pick your location."
	}
	return "Google did not take the reply just now; try again."
}

// openFollowUp opens one task for a 1 to 3 star review: on the matched contact when there is
// one, else on the review itself.
func (s *Reviews) openFollowUp(ctx context.Context, row *ent.Testimonial, rv gbp.Review) (*ent.Testimonial, error) {
	if s.FollowUp == nil {
		return row, errors.New("no task service")
	}
	entityType, entityID := "google_review", row.ID
	if cid, err := uuid.Parse(metaString(row, metaContactID)); err == nil {
		entityType, entityID = "contact", cid
	}
	title := clipRunes(fmt.Sprintf("Answer %s's %d star Google review", row.AuthorName, rv.Stars), 255)
	desc := "Google review: " + clipRunes(row.Body, 600) + "\n\nA draft reply waits in Search, Reviews. Low ratings are never answered automatically."
	id, err := s.FollowUp(ctx, row.TenantID, entityType, entityID, title, desc)
	if err != nil {
		return row, err
	}
	return row.Update().SetMetadata(mergeMeta(row.Metadata, map[string]any{metaFollowUpID: id.String()})).Save(ctx)
}

func (s *Reviews) warn(msg string, tid uuid.UUID, err error) {
	if s.Logger != nil {
		s.Logger.Warn(msg, zap.String("tenant", tid.String()), zap.Error(err))
	}
}
