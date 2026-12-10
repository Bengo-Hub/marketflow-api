package inbox

import (
	"context"
	"time"

	entsql "entgo.io/ent/dialect/sql"
	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/activity"
	"github.com/google/uuid"
)

// ReplyItem is one answer that went out for an inbox item, shown threaded under it.
type ReplyItem struct {
	Text string    `json:"text"`
	At   time.Time `json:"at"`
	// By is "person" (someone on the team), "vera" (the assistant) or "auto_reply".
	By string `json:"by"`
	// Private: sent as the one private message to a commenter, not under the comment.
	Private bool `json:"private,omitempty"`
}

// sentBy names who sent an outbound reply, stored on it as metadata.sent_by.
func sentBy(ctx context.Context, by *uuid.UUID) string {
	if by != nil {
		return "person"
	}
	if l, ok := ctx.Value(handlerKey{}).(string); ok && l == "vera" {
		return "vera"
	}
	return "auto_reply"
}

// replyFrom reads an outbound Activity. Replies stored before sent_by existed fall back to the
// auto flag.
func replyFrom(o *ent.Activity) ReplyItem {
	r := ReplyItem{At: o.PerformedAt, By: str(o.Metadata, "sent_by")}
	if o.Body != nil {
		r.Text = *o.Body
	}
	if r.By == "" {
		r.By = "person"
		if auto, _ := o.Metadata["auto"].(bool); auto {
			r.By = "auto_reply"
		}
	}
	r.Private, _ = o.Metadata["private_reply"].(bool)
	return r
}

// attachReplies loads the replies to one page of inbox items in a single query and threads each
// under its item, oldest first. Replies are never older than the item they answer, so the
// performed_at bound keeps the query on the (tenant_id, activity_type, performed_at) index.
func attachReplies(ctx context.Context, db *ent.Client, tid uuid.UUID, rows []*ent.Activity, items []Item) error {
	if len(rows) == 0 {
		return nil
	}
	ids := make([]any, 0, len(rows))
	oldest := rows[0].PerformedAt
	index := make(map[string]int, len(rows))
	for i, a := range rows {
		ids = append(ids, a.ID.String())
		index[a.ID.String()] = i
		if a.PerformedAt.Before(oldest) {
			oldest = a.PerformedAt
		}
	}
	out, err := db.Activity.Query().
		Where(activity.TenantID(tid), activity.ActivityTypeIn("comment", "dm"), activity.DirectionEQ("outbound"),
			activity.PerformedAtGTE(oldest),
			func(s *entsql.Selector) {
				s.Where(entsql.P(func(b *entsql.Builder) {
					b.WriteString(s.C(activity.FieldMetadata) + "->>'in_reply_to' IN (").Args(ids...).WriteString(")")
				}))
			}).
		Order(ent.Asc(activity.FieldPerformedAt), ent.Asc(activity.FieldID)).
		All(ctx)
	if err != nil {
		return err
	}
	for _, o := range out {
		if i, ok := index[str(o.Metadata, "in_reply_to")]; ok {
			items[i].Replies = append(items[i].Replies, replyFrom(o))
		}
	}
	return nil
}
