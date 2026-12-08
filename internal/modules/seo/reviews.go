package seo

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/contact"
	"github.com/bengobox/marketflow-api/internal/ent/testimonial"
	"github.com/bengobox/marketflow-api/internal/integrations/gbp"
)

// Google reviews are kept as testimonials with source "google" (no new table): the stars, the
// words and the reviewer's name as Google shows it, for display only. The name is never copied
// into the CRM; a review links to a contact only when exactly one contact has that full name.
// A review waits as a pending testimonial, so it is published on /p/ only if the business
// approves it there. The reply's state lives in the row's metadata under "reply".
const SourceGoogle = "google"

// Reply states.
const (
	ReplyNone     = "none"      // no draft yet (the writer was not reachable, or the plan has no replies)
	ReplyDraft    = "draft"     // waits for a person
	ReplySent     = "sent"      // sent from MarketFlow
	ReplyOnGoogle = "on_google" // Google already shows a reply written elsewhere
	ReplyFailed   = "failed"    // Google or ordering refused; the person may send again
)

// Metadata keys of a Google review row.
const (
	metaReviewID   = "google_review_id"
	metaCreated    = "review_created_at"
	metaUpdated    = "review_updated_at"
	metaHasText    = "has_text"
	metaContactID  = "crm_contact_id"
	metaReply      = "reply"
	metaFollowUpID = "follow_up_task_id"
)

// ReviewFingerprint is the dedupe key of a Google review: its Google id, so an edited review
// updates the same row.
func ReviewFingerprint(reviewID string) string {
	sum := sha256.Sum256([]byte("google-review:" + reviewID))
	return hex.EncodeToString(sum[:])
}

// stars is the body of a review with no words (a testimonial always has a body).
func stars(n int) string {
	n = max(1, min(5, n))
	return strings.Repeat("★", n) + strings.Repeat("☆", 5-n)
}

// saveReview creates or updates the row for one review and returns it with whether it is new.
func saveReview(ctx context.Context, db *ent.Client, tid uuid.UUID, rv gbp.Review) (*ent.Testimonial, bool, error) {
	fp := ReviewFingerprint(rv.ID)
	body, hasText := strings.TrimSpace(rv.Text), true
	if body == "" {
		body, hasText = stars(rv.Stars), false
	}
	author := strings.TrimSpace(rv.AuthorName)
	if author == "" {
		author = "A Google user"
	}
	author = clipRunes(author, 120)
	rating := max(1, min(5, rv.Stars))
	existing, err := db.Testimonial.Query().Where(testimonial.TenantID(tid), testimonial.FingerprintEQ(fp)).First(ctx)
	if err != nil && !ent.IsNotFound(err) {
		return nil, false, err
	}
	if existing != nil {
		meta := mergeMeta(existing.Metadata, map[string]any{metaUpdated: rv.UpdateTime.UTC().Format(time.RFC3339), metaHasText: hasText})
		if rv.Reply != nil && replyOf(existing).Status != ReplySent {
			meta[metaReply] = map[string]any{"status": ReplyOnGoogle, "text": rv.Reply.Comment}
		}
		row, err := existing.Update().SetBody(body).SetRating(rating).SetAuthorName(author).SetMetadata(meta).Save(ctx)
		return row, false, err
	}
	meta := map[string]any{metaReviewID: rv.ID, metaCreated: rv.CreateTime.UTC().Format(time.RFC3339),
		metaUpdated: rv.UpdateTime.UTC().Format(time.RFC3339), metaHasText: hasText,
		metaReply: map[string]any{"status": ReplyNone}}
	if rv.Reply != nil {
		meta[metaReply] = map[string]any{"status": ReplyOnGoogle, "text": rv.Reply.Comment}
	}
	if cid := matchContact(ctx, db, tid, author); cid != uuid.Nil {
		meta[metaContactID] = cid.String()
	}
	row, err := db.Testimonial.Create().SetTenantID(tid).SetAuthorName(author).SetAuthorRole("Google review").
		SetBody(body).SetRating(rating).SetIsPublished(false).SetStatus("pending").SetSource(SourceGoogle).
		SetFingerprint(fp).SetMetadata(meta).Save(ctx)
	if ent.IsConstraintError(err) {
		row, err = db.Testimonial.Query().Where(testimonial.TenantID(tid), testimonial.FingerprintEQ(fp)).Only(ctx)
		return row, false, err
	}
	return row, err == nil, err
}

// matchContact is the one contact with the reviewer's full name, uuid.Nil when none or several.
// A one-word name never matches: too many people share it.
func matchContact(ctx context.Context, db *ent.Client, tid uuid.UUID, name string) uuid.UUID {
	parts := strings.Fields(name)
	if len(parts) < 2 {
		return uuid.Nil
	}
	first, last := parts[0], strings.Join(parts[1:], " ")
	ids, err := db.Contact.Query().Where(contact.TenantIDEQ(tid), contact.FirstNameEqualFold(first),
		contact.LastNameEqualFold(last)).Limit(2).IDs(ctx)
	if err != nil || len(ids) != 1 {
		return uuid.Nil
	}
	return ids[0]
}

// ReplyState is a review's reply as stored.
type ReplyState struct {
	Status  string `json:"status"`
	Draft   string `json:"draft,omitempty"`
	Text    string `json:"text,omitempty"` // what Google shows
	SentAt  string `json:"sent_at,omitempty"`
	SentBy  string `json:"sent_by,omitempty"` // "vera" for an automatic reply, else the user id
	Error   string `json:"error,omitempty"`
	Drafted string `json:"drafted_at,omitempty"`
}

func replyOf(t *ent.Testimonial) ReplyState {
	m, _ := t.Metadata[metaReply].(map[string]any)
	s := func(k string) string { v, _ := m[k].(string); return v }
	st := ReplyState{Status: s("status"), Draft: s("draft"), Text: s("text"), SentAt: s("sent_at"), SentBy: s("sent_by"),
		Error: s("error"), Drafted: s("drafted_at")}
	if st.Status == "" {
		st.Status = ReplyNone
	}
	return st
}

func (r ReplyState) meta() map[string]any {
	out := map[string]any{"status": r.Status}
	for k, v := range map[string]string{"draft": r.Draft, "text": r.Text, "sent_at": r.SentAt, "sent_by": r.SentBy,
		"error": r.Error, "drafted_at": r.Drafted} {
		if v != "" {
			out[k] = v
		}
	}
	return out
}

// setReply stores the reply state on the row.
func setReply(ctx context.Context, t *ent.Testimonial, r ReplyState) (*ent.Testimonial, error) {
	return t.Update().SetMetadata(mergeMeta(t.Metadata, map[string]any{metaReply: r.meta()})).Save(ctx)
}

func metaString(t *ent.Testimonial, k string) string {
	v, _ := t.Metadata[k].(string)
	return v
}

func clipRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}
