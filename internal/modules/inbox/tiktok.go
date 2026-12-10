package inbox

import (
	"context"
	"errors"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/encryption"
	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/connectedaccount"
	"github.com/bengobox/marketflow-api/internal/integrations/tiktok"
)

// TikTok comments in the inbox (Phase 8 step 7): replies, hiding and deleting go through the
// API for Business Accounts API with the business account's own token. The items come from
// worker/tiktok_comments.go; metadata account_id is the business_id (open_id) and post_id the
// video.

// tiktokAccounts is the Accounts API client; a variable so tests point it at a stub.
var tiktokAccounts = tiktok.NewAccountsClient()

// tiktokTokenFor is the business account's access token; a variable so tests need no TikTok.
var tiktokTokenFor = func(ctx context.Context, db *ent.Client, keys *encryption.KeyProvider, acc *ent.ConnectedAccount) (string, error) {
	t := tiktok.NewBusinessTokens(db, keys)
	t.Client = tiktokAccounts
	return t.AccessToken(ctx, acc)
}

// tiktokToken is a fresh access token for the TikTok account that received the item (access
// tokens last a day; BusinessTokens renews them).
func tiktokToken(ctx context.Context, db *ent.Client, keys *encryption.KeyProvider, tid uuid.UUID, a *ent.Activity) (string, error) {
	accID, _ := uuid.Parse(str(a.Metadata, "connected_account_id"))
	acc, err := db.ConnectedAccount.Query().
		Where(connectedaccount.IDEQ(accID), connectedaccount.TenantIDEQ(tid), connectedaccount.StatusEQ("active")).Only(ctx)
	if err != nil {
		return "", ErrNoAccount
	}
	return tiktokTokenFor(ctx, db, keys, acc)
}

// errTikTokTarget means the item lacks the account or video TikTok needs.
var errTikTokTarget = errors.New("this TikTok comment has no account or video recorded")

// tiktokReply answers the comment publicly (TikTok allows 150 characters).
func tiktokReply(ctx context.Context, token string, a *ent.Activity, text string) (string, error) {
	biz, video, comment := str(a.Metadata, "account_id"), str(a.Metadata, "post_id"), derefOr(a.ExternalRef)
	if biz == "" || video == "" || comment == "" {
		return "", errTikTokTarget
	}
	return tiktokAccounts.ReplyToComment(ctx, token, biz, video, comment, text)
}

// tiktokHide hides or shows a comment again.
func tiktokHide(ctx context.Context, token string, a *ent.Activity, hide bool) error {
	biz, video, comment := str(a.Metadata, "account_id"), str(a.Metadata, "post_id"), derefOr(a.ExternalRef)
	if biz == "" || video == "" || comment == "" {
		return errTikTokTarget
	}
	return tiktokAccounts.HideComment(ctx, token, biz, video, comment, hide)
}

// tiktokDelete deletes a comment.
func tiktokDelete(ctx context.Context, token string, a *ent.Activity) error {
	biz, comment := str(a.Metadata, "account_id"), derefOr(a.ExternalRef)
	if biz == "" || comment == "" {
		return errTikTokTarget
	}
	return tiktokAccounts.DeleteComment(ctx, token, biz, comment)
}
