package integrations

import (
	"context"
	"testing"

	"github.com/google/uuid"
)

// TikTok's sign-ins for ads, posting and comments are one connection to the business and one slot
// of max_integrations (owner, 2026-12-27); every other provider keeps its own.
func TestTikTokIsOneConnection(t *testing.T) {
	db := openRevokeDB(t)
	ctx := context.Background()
	tid := uuid.New()
	db.Tenant.Create().SetID(tid).SetName("PC " + tid.String()).SetSlug("pc-" + tid.String()).ExecX(ctx)
	t.Cleanup(func() { _ = db.Tenant.DeleteOneID(tid).Exec(ctx) })
	add := func(platform, typ, status string) {
		a := db.ConnectedAccount.Create().SetTenantID(tid).SetPlatform(platform).SetAccountType(typ).
			SetExternalID(typ).SetDisplayName(typ).SetStatus(status).SaveX(ctx)
		t.Cleanup(func() { _ = db.ConnectedAccount.DeleteOneID(a.ID).Exec(ctx) })
	}
	check := func(want int, when string) {
		t.Helper()
		if n, err := CountConnected(ctx, db, tid); err != nil || n != want {
			t.Fatalf("%s: %d connections (%v), want %d", when, n, err, want)
		}
	}
	check(0, "nothing connected")
	if IsConnected(ctx, db, tid, "tiktok_ads") {
		t.Fatal("a first TikTok sign-in takes a slot")
	}
	add("tiktok", AccountTikTokAdvertiser, "active")
	check(1, "TikTok ads")
	for _, p := range []string{"tiktok_ads", providerTikTok, providerTikTokBusiness} {
		if !IsConnected(ctx, db, tid, p) {
			t.Fatalf("%s goes with the TikTok connection already there", p)
		}
	}
	add("tiktok", AccountTikTokCreator, "active")
	add("tiktok", AccountTikTokBusiness, "active")
	check(1, "ads, posting and comments")
	add(PlatformMeta, AccountFacebookPage, "active")
	add(PlatformMeta, AccountMetaAdAccount, "active")
	check(2, "with Meta")
	if IsConnected(ctx, db, tid, providerYouTube) {
		t.Fatal("YouTube still takes its own slot")
	}
}
