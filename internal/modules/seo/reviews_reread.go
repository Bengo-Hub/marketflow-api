package seo

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/testimonial"
	"github.com/bengobox/marketflow-api/internal/integrations/gbp"
)

// Google lets an app keep Business Profile content for 30 days before it reads it again (owner,
// 2026-12-16: read every review again at least every 30 days and remove one Google no longer
// returns; a testimonial stays while Google still shows it). The daily run reads only what changed,
// so once in fullReadEvery it reads the whole list: every stored review gets Google's current words
// and stars, and one Google left out is marked. The next day's run reads the whole list again, and a
// review missing both times is deleted, published testimonial included. Two reads, so one odd answer
// from Google never empties a business's page.
const (
	// fullReadEvery leaves days to spare for the second read and for a day Google does not answer.
	fullReadEvery = 25 * 24 * time.Hour
	// missingWait is the least time between the read that missed a review and the one that removes it.
	missingWait = 12 * time.Hour
	// fullReadPages bounds a whole read (50 reviews a page).
	fullReadPages = 200

	metaFullReadAt  = "reviews_full_read_at" // on the connected account
	metaMissingFrom = "missing_on_google_at" // on the review's row
)

// fullReadDue reports whether the whole list must be read now.
func fullReadDue(acc *ent.ConnectedAccount, now time.Time) bool {
	v, _ := acc.Metadata[metaFullReadAt].(string)
	t, err := time.Parse(time.RFC3339, v)
	return err != nil || now.Sub(t) >= fullReadEvery
}

// refresh gives a stored review Google's current words and stars. A review from before the first
// lookback that was never stored stays out: nobody wants follow-ups for years-old reviews.
func (s *Reviews) refresh(ctx context.Context, tid uuid.UUID, rv gbp.Review, res *SyncResult) {
	stored, err := s.DB.Testimonial.Query().Where(testimonial.TenantID(tid), testimonial.SourceEQ(SourceGoogle),
		testimonial.FingerprintEQ(ReviewFingerprint(rv.ID))).Exist(ctx)
	if err == nil && stored {
		_, _, err = saveReview(ctx, s.DB, tid, rv)
		res.Refreshed++
	}
	if err != nil {
		s.warn("review not read again", tid, err)
	}
}

// removeMissing marks the stored reviews a whole read did not return and deletes the ones an
// earlier whole read missed too. It answers whether marked rows still wait for that second read.
// seen holds the fingerprints Google returned; total is Google's own count.
func (s *Reviews) removeMissing(ctx context.Context, tid uuid.UUID, seen map[string]bool, total int, started time.Time, res *SyncResult) (waiting bool, err error) {
	if len(seen) < total {
		return false, fmt.Errorf("Google counts %d reviews and returned %d", total, len(seen))
	}
	rows, err := s.DB.Testimonial.Query().Where(testimonial.TenantID(tid), testimonial.SourceEQ(SourceGoogle)).All(ctx)
	if err != nil {
		return false, err
	}
	for _, row := range rows {
		// The fingerprint decides: a row without one, or made during this run, is left alone.
		if row.Fingerprint == nil || !row.CreatedAt.Before(started) {
			continue
		}
		mark := metaString(row, metaMissingFrom)
		if seen[*row.Fingerprint] {
			if mark != "" {
				err = row.Update().SetMetadata(mergeMeta(row.Metadata, map[string]any{metaMissingFrom: ""})).Exec(ctx)
			}
		} else if t, perr := time.Parse(time.RFC3339, mark); perr == nil && started.Sub(t) >= missingWait {
			if err = s.DB.Testimonial.DeleteOne(row).Exec(ctx); err == nil {
				res.Removed++
			}
		} else {
			waiting = true
			if perr != nil {
				err = row.Update().SetMetadata(mergeMeta(row.Metadata, map[string]any{metaMissingFrom: started.Format(time.RFC3339)})).Exec(ctx)
			}
		}
		if err != nil && !ent.IsNotFound(err) {
			return waiting, err
		}
	}
	return waiting, nil
}
