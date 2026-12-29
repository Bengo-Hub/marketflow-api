// Package metalock remembers that Facebook has locked an ad account's changes. Meta answers every
// change with code 31 until the account's owner confirms who they are in Ads Manager, and only a
// change shows it: reads go on as before (Herine's account, 2026-12-28, twice in one day, the second
// time after eight deletes in two minutes). So the last such answer is kept on the account: the setup
// checklist and the Boost form say it before the owner fills anything in, and MarketFlow's own daily
// changes wait instead of adding to it.
package metalock

import (
	"context"
	"time"

	entsql "entgo.io/ent/dialect/sql"
	"entgo.io/ent/dialect/sql/sqljson"
	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/connectedaccount"
	"github.com/bengobox/marketflow-api/internal/integrations/meta"
)

const (
	key = "facebook_lock_at"
	// keep is how long an answer counts. Nothing tells MarketFlow that the owner confirmed, so an old
	// answer is not held against the account for ever.
	keep = 7 * 24 * time.Hour
)

// Note records what Meta's answer to a change says about the lock: code 31 sets it, a change Meta
// took ends it, any other refusal says nothing.
func Note(ctx context.Context, db *ent.Client, account uuid.UUID, answer error) error {
	switch {
	case meta.NeedsPerson(answer):
		return Set(ctx, db, account)
	case answer == nil:
		return Clear(ctx, db, account)
	}
	return nil
}

// Set records a lock seen now.
func Set(ctx context.Context, db *ent.Client, account uuid.UUID) error {
	at := time.Now().UTC().Format(time.RFC3339)
	return db.ConnectedAccount.Update().Where(connectedaccount.IDEQ(account)).
		Modify(func(u *entsql.UpdateBuilder) {
			u.Set(connectedaccount.FieldMetadata, entsql.ExprFunc(func(b *entsql.Builder) {
				b.WriteString("(COALESCE(" + connectedaccount.FieldMetadata + ", '{}'::jsonb) || jsonb_build_object('" + key + "', ")
				b.Arg(at)
				b.WriteString("::text))")
			}))
		}).Exec(ctx)
}

// Clear forgets the lock. An account without one is not written.
func Clear(ctx context.Context, db *ent.Client, account uuid.UUID) error {
	return db.ConnectedAccount.Update().
		Where(connectedaccount.IDEQ(account), func(s *entsql.Selector) {
			s.Where(sqljson.HasKey(connectedaccount.FieldMetadata, sqljson.Path(key)))
		}).
		Modify(func(u *entsql.UpdateBuilder) {
			u.Set(connectedaccount.FieldMetadata, entsql.Expr(connectedaccount.FieldMetadata+" - '"+key+"'"))
		}).Exec(ctx)
}

// Since is when Facebook last answered with the lock, false when it did not, or did so long ago.
func Since(a *ent.ConnectedAccount, now time.Time) (time.Time, bool) {
	if a == nil {
		return time.Time{}, false
	}
	s, _ := a.Metadata[key].(string)
	at, err := time.Parse(time.RFC3339, s)
	if err != nil || now.Sub(at) > keep {
		return time.Time{}, false
	}
	return at, true
}
