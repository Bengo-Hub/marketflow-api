package worker

import (
	"context"
	"encoding/json"

	entsql "entgo.io/ent/dialect/sql"
	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/campaign"
	"github.com/bengobox/marketflow-api/internal/ent/chatsession"
)

// setKeys sets these keys of a row's metadata column in one UPDATE. Every other key stays as it is
// now, not as it was when the row was read.
func setKeys(patch map[string]any) (func(*entsql.UpdateBuilder), error) {
	raw, err := json.Marshal(patch)
	if err != nil {
		return nil, err
	}
	const col = "metadata"
	return func(u *entsql.UpdateBuilder) {
		u.Set(col, entsql.ExprFunc(func(b *entsql.Builder) {
			b.WriteString("((CASE WHEN jsonb_typeof(" + col + ") = 'object' THEN " + col + " ELSE '{}'::jsonb END) || ")
			b.Arg(string(raw))
			b.WriteString("::jsonb)")
		}))
	}, nil
}

func mergeCampaignMeta(ctx context.Context, db *ent.Client, id uuid.UUID, patch map[string]any) error {
	set, err := setKeys(patch)
	if err != nil {
		return err
	}
	return db.Campaign.Update().Where(campaign.ID(id)).Modify(set).Exec(ctx)
}

func mergeChatMeta(ctx context.Context, db *ent.Client, id uuid.UUID, patch map[string]any) error {
	set, err := setKeys(patch)
	if err != nil {
		return err
	}
	return db.ChatSession.Update().Where(chatsession.ID(id)).Modify(set).Exec(ctx)
}
