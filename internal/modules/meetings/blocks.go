package meetings

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/scheduledmeeting"
	"github.com/bengobox/marketflow-api/internal/modules/tenant/metastore"
)

// Time blocks (owner 2026-12-01): a business marks the times it is busy with something other
// than a meeting (a site visit, a school run, a planned event) on its calendar, and booking never
// offers them. They live in the business's metadata under "booking_blocks", apart from the
// booking settings so saving the settings form never wipes them. Blocks that have ended are
// dropped on the next write.

const (
	metaBookingBlocks = "booking_blocks"
	maxBlocks         = 500
	maxBlockTitle     = 120
	maxBlockNote      = 500
	maxBlockLength    = 14 * 24 * time.Hour
	maxBlockAhead     = 366 * 24 * time.Hour
)

// TimeBlock is one stretch of time the business is not bookable.
type TimeBlock struct {
	ID        string    `json:"id"`
	Title     string    `json:"title"`
	Note      string    `json:"note,omitempty"`
	StartAt   time.Time `json:"start_at"`
	EndAt     time.Time `json:"end_at"`
	CreatedBy string    `json:"created_by,omitempty"`
	CreatedAt time.Time `json:"created_at"`
}

// TimeBlockInput is what an owner sends to add a block.
type TimeBlockInput struct {
	Title   string    `json:"title"`
	Note    string    `json:"note,omitempty"`
	StartAt time.Time `json:"start_at"`
	EndAt   time.Time `json:"end_at"`
}

// ErrInvalidBlock wraps what is wrong with a block, for the owner.
var ErrInvalidBlock = errors.New("invalid time block")

// ErrBlockNotFound: no block with that id.
var ErrBlockNotFound = errors.New("time block not found")

// LoadTimeBlocks is the business's blocks, earliest first. A broken value reads as none.
func LoadTimeBlocks(ctx context.Context, db *ent.Client, tenantID uuid.UUID) []TimeBlock {
	t, err := db.Tenant.Get(ctx, tenantID)
	if err != nil {
		return nil
	}
	raw, ok := t.Metadata[metaBookingBlocks]
	if !ok {
		return nil
	}
	var out []TimeBlock
	if b, err := json.Marshal(raw); err != nil || json.Unmarshal(b, &out) != nil {
		return nil
	}
	slices.SortFunc(out, func(a, b TimeBlock) int { return a.StartAt.Compare(b.StartAt) })
	return out
}

// blocksBetween are the blocks overlapping [from, to), as busy intervals.
func blocksBetween(ctx context.Context, db *ent.Client, tenantID uuid.UUID, from, to time.Time) []Interval {
	var out []Interval
	for _, b := range LoadTimeBlocks(ctx, db, tenantID) {
		if b.StartAt.Before(to) && b.EndAt.After(from) {
			out = append(out, Interval{Start: b.StartAt, End: b.EndAt})
		}
	}
	return out
}

func (in *TimeBlockInput) validate(now time.Time) error {
	bad := func(msg string, a ...any) error { return fmt.Errorf("%w: %s", ErrInvalidBlock, fmt.Sprintf(msg, a...)) }
	in.Title, in.Note = strings.TrimSpace(in.Title), strings.TrimSpace(in.Note)
	switch {
	case in.Title == "" || len([]rune(in.Title)) > maxBlockTitle:
		return bad("give the block a name of at most %d characters", maxBlockTitle)
	case len([]rune(in.Note)) > maxBlockNote:
		return bad("the note is at most %d characters", maxBlockNote)
	case in.StartAt.IsZero() || in.EndAt.IsZero() || !in.EndAt.After(in.StartAt):
		return bad("the block must end after it starts")
	case in.EndAt.Sub(in.StartAt) > maxBlockLength:
		return bad("a block can last at most 14 days; use closed dates for longer leave")
	case !in.EndAt.After(now):
		return bad("that time has already passed")
	case in.StartAt.After(now.Add(maxBlockAhead)):
		return bad("a block can start at most a year ahead")
	}
	return nil
}

// AddBlockResult is the saved block and the meetings it overlaps (they stay booked; the owner
// can reschedule them).
type AddBlockResult struct {
	Block    TimeBlock               `json:"block"`
	Overlaps []*ent.ScheduledMeeting `json:"overlaps"`
}

// AddTimeBlock saves a block under the business's booking lock, so a visitor's booking and the
// block cannot both take the same time.
func AddTimeBlock(ctx context.Context, db *ent.Client, tenantID uuid.UUID, in TimeBlockInput, by string, now time.Time) (*AddBlockResult, error) {
	if err := in.validate(now); err != nil {
		return nil, err
	}
	block := TimeBlock{ID: uuid.NewString(), Title: in.Title, Note: in.Note, StartAt: in.StartAt.UTC(), EndAt: in.EndAt.UTC(), CreatedBy: by, CreatedAt: now.UTC()}
	err := withBookingLock(ctx, db, tenantID, func(tx *ent.Client) error {
		blocks := live(LoadTimeBlocks(ctx, tx, tenantID), now)
		if len(blocks) >= maxBlocks {
			return fmt.Errorf("%w: at most %d upcoming blocks; remove some first", ErrInvalidBlock, maxBlocks)
		}
		return metastore.SetKeys(ctx, tx, tenantID, map[string]any{metaBookingBlocks: append(blocks, block)})
	})
	if err != nil {
		return nil, err
	}
	overlaps, err := db.ScheduledMeeting.Query().
		Where(scheduledmeeting.TenantID(tenantID), scheduledmeeting.StatusEQ(StatusScheduled),
			scheduledmeeting.ScheduledAtLT(block.EndAt), scheduledmeeting.ScheduledAtGTE(block.StartAt.Add(-maxBookingMinutes*time.Minute))).
		Order(ent.Asc(scheduledmeeting.FieldScheduledAt)).
		All(ctx)
	if err != nil {
		return nil, fmt.Errorf("read meetings: %w", err)
	}
	hits := []*ent.ScheduledMeeting{}
	for _, m := range overlaps {
		if m.ScheduledAt.Add(time.Duration(max(m.DurationMinutes, 1)) * time.Minute).After(block.StartAt) {
			hits = append(hits, m)
		}
	}
	return &AddBlockResult{Block: block, Overlaps: hits}, nil
}

// DeleteTimeBlock removes one block.
func DeleteTimeBlock(ctx context.Context, db *ent.Client, tenantID uuid.UUID, id string, now time.Time) error {
	return withBookingLock(ctx, db, tenantID, func(tx *ent.Client) error {
		blocks := LoadTimeBlocks(ctx, tx, tenantID)
		i := slices.IndexFunc(blocks, func(b TimeBlock) bool { return b.ID == id })
		if i < 0 {
			return ErrBlockNotFound
		}
		return metastore.SetKeys(ctx, tx, tenantID, map[string]any{metaBookingBlocks: live(slices.Delete(blocks, i, i+1), now)})
	})
}

// live drops the blocks that have ended.
func live(blocks []TimeBlock, now time.Time) []TimeBlock {
	out := make([]TimeBlock, 0, len(blocks))
	for _, b := range blocks {
		if b.EndAt.After(now) {
			out = append(out, b)
		}
	}
	return out
}

// withBookingLock runs fn in a transaction holding the business's booking lock (the same one a
// booking takes).
func withBookingLock(ctx context.Context, db *ent.Client, tenantID uuid.UUID, fn func(tx *ent.Client) error) error {
	tx, err := db.Tx(ctx)
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1, 0))", "booking:"+tenantID.String()); err != nil {
		return fmt.Errorf("booking lock: %w", err)
	}
	if err := fn(tx.Client()); err != nil {
		return err
	}
	return tx.Commit()
}
