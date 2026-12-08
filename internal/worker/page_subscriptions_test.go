package worker

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"go.uber.org/zap"
)

type fakePageSubscriber struct {
	calls map[string]string // page id -> token
	fail  string            // page id Meta refuses
}

func (f *fakePageSubscriber) SubscribePageLeads(_ context.Context, tok, pageID string) error {
	f.calls[pageID] = tok
	if pageID == f.fail {
		return errors.New("refused")
	}
	return nil
}

func TestPageSubscriptionsCoverEveryActivePage(t *testing.T) {
	db := openWorkerTestDB(t)
	ctx := context.Background()
	tid := uuid.New()
	db.Tenant.Create().SetID(tid).SetName("Pages " + tid.String()).SetSlug("pages-" + tid.String()).SaveX(ctx)
	mk :=func(ext, typ, status string) uuid.UUID {
		acc := db.ConnectedAccount.Create().SetTenantID(tid).SetPlatform("meta").SetAccountType(typ).
			SetExternalID(ext).SetDisplayName(ext).SetTokenCiphertext("sealed-" + ext).SetStatus(status).SaveX(ctx)
		return acc.ID
	}
	ok := mk("pg-ok", "facebook_page", "active")
	bad := mk("pg-bad", "facebook_page", "active")
	mk("pg-off", "facebook_page", "revoked")
	mk("ig-1", "instagram_business", "active")

	f := &fakePageSubscriber{calls: map[string]string{}, fail: "pg-bad"}
	p := NewPageSubscriptions(db, nil, f, zap.NewNop())
	p.batch = 1 // pages through the keyset
	p.decrypt = func(_ context.Context, c string) (string, error) { return "tok:" + c, nil }

	// The shared test database holds other tests' Pages too, so only this tenant's are checked.
	if _, failed := p.Tick(ctx); failed < 1 {
		t.Fatalf("the refused Page must count as failed")
	}
	if f.calls["pg-ok"] != "tok:sealed-pg-ok" || f.calls["pg-bad"] == "" {
		t.Fatalf("both active Pages, with their own token: %v", f.calls["pg-ok"])
	}
	if _, ok := f.calls["pg-off"]; ok {
		t.Fatal("a revoked Page must be skipped")
	}
	if _, ok := f.calls["ig-1"]; ok {
		t.Fatal("an Instagram account is not a Page")
	}
	if md := db.ConnectedAccount.GetX(ctx, ok).Metadata; md["page_webhooks"] != "on" {
		t.Fatalf("ok page: %v", md)
	}
	if md := db.ConnectedAccount.GetX(ctx, bad).Metadata; md["page_webhooks"] != "failed" || md["page_webhooks_error"] != "refused" {
		t.Fatalf("refused page: %v", md)
	}
}
