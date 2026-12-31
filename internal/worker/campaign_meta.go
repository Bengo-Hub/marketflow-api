package worker

import (
	"context"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/campaign"
	"github.com/bengobox/marketflow-api/internal/ent/chatsession"
	"github.com/bengobox/marketflow-api/internal/platform/metakeys"
)

func mergeCampaignMeta(ctx context.Context, db *ent.Client, id uuid.UUID, patch map[string]any) error {
	set, err := metakeys.Set(patch)
	if err != nil {
		return err
	}
	return db.Campaign.Update().Where(campaign.ID(id)).Modify(set).Exec(ctx)
}

func mergeChatMeta(ctx context.Context, db *ent.Client, id uuid.UUID, patch map[string]any) error {
	set, err := metakeys.Set(patch)
	if err != nil {
		return err
	}
	return db.ChatSession.Update().Where(chatsession.ID(id)).Modify(set).Exec(ctx)
}
