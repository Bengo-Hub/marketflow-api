package integrations

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/encryption"
	"github.com/bengobox/marketflow-api/internal/ent/connectedaccount"
	"github.com/bengobox/marketflow-api/internal/integrations/gbp"
)

// A tenant has one Business Profile row: saving again (a reconnect, or the import run twice)
// rewrites it, the tokens are sealed, and the gbp store reads it back as connected.
func TestSaveGBPConnectionKeepsOneRow(t *testing.T) {
	db := openRevokeDB(t)
	ctx := context.Background()
	tid := uuid.New()
	db.Tenant.Create().SetID(tid).SetName("GBP " + tid.String()).SetSlug("gbp-" + tid.String()).ExecX(ctx)
	t.Cleanup(func() {
		_, _ = db.ConnectedAccount.Delete().Where(connectedaccount.TenantID(tid)).Exec(ctx)
		_ = db.Tenant.DeleteOneID(tid).Exec(ctx)
	})
	key, err := encryption.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	keys := encryption.NewKeyProvider(nil, key)
	in := GBPConnectionInput{Account: "accounts/1", Location: "accounts/1/locations/9", LocationName: "The Nook",
		PlaceID: "ChIJN1t_tDeuEmsRUsoyG83frY4", Access: "at", Refresh: "rt", Scopes: []string{ScopeBusinessManage},
		AccessExpires: time.Now().Add(time.Hour), Via: "ordering"}
	if _, err := SaveGBPConnection(ctx, db, keys.Encrypt, tid, nil, in); err != nil {
		t.Fatal(err)
	}
	in.Refresh = "rt2"
	row, err := SaveGBPConnection(ctx, db, keys.Encrypt, tid, nil, in)
	if err != nil {
		t.Fatal(err)
	}
	if n := db.ConnectedAccount.Query().Where(connectedaccount.TenantID(tid), connectedaccount.AccountTypeEQ(gbp.AccountType)).CountX(ctx); n != 1 {
		t.Fatalf("rows: %d", n)
	}
	if row.RefreshCiphertext == "rt2" || row.RefreshCiphertext == "" {
		t.Fatal("refresh token not sealed")
	}
	if plain, err := keys.Decrypt(ctx, row.RefreshCiphertext); err != nil || plain != "rt2" {
		t.Fatalf("refresh token %q %v", plain, err)
	}
	c := gbp.FromRow(row)
	if c == nil || c.Location != "accounts/1/locations/9" || c.Account != "accounts/1" || c.PlaceID != in.PlaceID {
		t.Fatalf("connection %+v", c)
	}
	if _, err := SaveGBPConnection(ctx, db, keys.Encrypt, tid, nil, GBPConnectionInput{Account: "accounts/1"}); err == nil {
		t.Fatal("a connection without a refresh token must be refused")
	}
}
