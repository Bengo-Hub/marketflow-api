package integrations

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/encryption"
	"github.com/bengobox/marketflow-api/internal/ent/connectedaccount"
	"github.com/bengobox/marketflow-api/internal/ent/providersetting"
	"github.com/bengobox/marketflow-api/internal/integrations/google"
)

// Calendar, YouTube and Google Ads share one Google grant. Disconnecting one while another is
// connected keeps the grant (revoking would break the other); the last one hands it back, so the
// next connect shows Google's full consent screen.
func TestGoogleGrantGoesBackWithTheLastGoogleIntegration(t *testing.T) {
	db := openRevokeDB(t)
	ctx := context.Background()
	tid := uuid.New()
	db.Tenant.Create().SetID(tid).SetName("GD " + tid.String()).SetSlug("gd-" + tid.String()).ExecX(ctx)
	t.Cleanup(func() {
		_, _ = db.ConnectedAccount.Delete().Where(connectedaccount.TenantID(tid)).Exec(ctx)
		_, _ = db.ProviderSetting.Delete().Where(providersetting.TenantIDEQ(tid.String())).Exec(ctx)
		_ = db.Tenant.DeleteOneID(tid).Exec(ctx)
	})
	key, err := encryption.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	keys := encryption.NewKeyProvider(nil, key)
	var revokes atomic.Int32
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { revokes.Add(1) }))
	defer fake.Close()
	h := NewHandler(db, []byte("0123456789abcdef0123456789abcdef"), keys, zap.NewNop())
	h.googleOAuth = google.OAuth{RevokeURL: fake.URL + "/revoke"}

	sealed, err := keys.Encrypt(ctx, "calendar-rt")
	if err != nil {
		t.Fatal(err)
	}
	db.ProviderSetting.Create().SetTenantID(tid.String()).SetProviderType(providerGoogleCalendar).SetProviderName("oauth").
		SetKey("refresh_token").SetValue(sealed).SetIsEncrypted(true).SetIsActive(true).ExecX(ctx)
	ytSealed, _ := keys.Encrypt(ctx, "youtube-rt")
	db.ConnectedAccount.Create().SetTenantID(tid).SetPlatform(PlatformGoogle).SetAccountType(AccountYouTubeChannel).
		SetExternalID("UC1").SetDisplayName("Channel").SetStatus("active").SetRefreshCiphertext(ytSealed).ExecX(ctx)

	// YouTube goes while Calendar stays: the grant is kept.
	if h.revokeGoogleOnDisconnect(ctx, tid.String(), providerYouTube) || revokes.Load() != 0 {
		t.Fatalf("grant revoked while Calendar still uses it (revokes=%d)", revokes.Load())
	}
	if _, err := h.revokeAccounts(ctx, tid.String(), providerYouTube); err != nil {
		t.Fatal(err)
	}
	// Calendar is the last one: the grant goes back.
	db.ProviderSetting.Update().Where(providersetting.TenantIDEQ(tid.String()), providersetting.ProviderTypeEQ(providerGoogleCalendar)).
		SetIsActive(false).ExecX(ctx)
	if !h.revokeGoogleOnDisconnect(ctx, tid.String(), providerGoogleCalendar) || revokes.Load() != 1 {
		t.Fatalf("last Google integration did not revoke (revokes=%d)", revokes.Load())
	}
}
