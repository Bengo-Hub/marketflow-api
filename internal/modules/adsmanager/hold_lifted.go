package adsmanager

import (
	"context"
	"time"

	entsql "entgo.io/ent/dialect/sql"
	"entgo.io/ent/dialect/sql/sqljson"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/campaign"
)

// heldFor is how long a boost that stopped on Facebook's hold is still worth a mail once it is over.
const heldFor = 30 * 24 * time.Hour

// HoldLifted puts "one press is left" on every boost of this ad account that stopped on Facebook's
// hold, and answers them. Facebook has just passed a test ad on the account (adsetup testLock). None is
// started: see liftedRemedy.
func HoldLifted(ctx context.Context, db *ent.Client, account *ent.ConnectedAccount, now time.Time) ([]FailedLaunch, error) {
	path := func(keys ...string) sqljson.Option { return sqljson.Path(append([]string{"launch"}, keys...)...) }
	rows, err := db.Campaign.Query().
		Where(campaign.TenantIDEQ(account.TenantID), campaign.StatusEQ(CampaignFailed), campaign.CreatedAtGT(now.Add(-heldFor)), func(s *entsql.Selector) {
			s.Where(sqljson.ValueEQ(campaign.FieldMetadata, account.ID.String(), path("plan", "ad_account_connected_id")))
			s.Where(sqljson.ValueEQ(campaign.FieldMetadata, StageFailed, path("state", "stage")))
		}).
		Order(ent.Desc(campaign.FieldCreatedAt)).Limit(20).All(ctx)
	if err != nil {
		return nil, err
	}
	var out []FailedLaunch
	for _, c := range rows {
		st := launchOf(c).State
		if !heldByFacebook(st.Error) || retryable(c.Status, st) != nil {
			continue
		}
		was := st.Error
		st.Error = holdLifted
		n, err := db.Campaign.Update().
			// Only while it still says what was read: the owner may press Try again at this moment.
			Where(campaign.IDEQ(c.ID), campaign.StatusEQ(CampaignFailed), func(s *entsql.Selector) {
				s.Where(sqljson.ValueEQ(campaign.FieldMetadata, was, path("state", "error")))
			}).
			Modify(func(u *entsql.UpdateBuilder) {
				u.Set(campaign.FieldMetadata, entsql.ExprFunc(func(b *entsql.Builder) {
					b.WriteString("jsonb_set(" + campaign.FieldMetadata + ", '{launch,state,error}', to_jsonb(")
					b.Arg(holdLifted)
					b.WriteString("::text))")
				}))
			}).Save(ctx)
		if err != nil {
			return out, err
		}
		if n > 0 {
			out = append(out, FailedLaunch{TenantID: c.TenantID, CampaignID: c.ID, Name: c.Name, Reason: st.Error, At: now, CanRetry: true, Remedy: remedyAt(c, st)})
		}
	}
	return out, nil
}
