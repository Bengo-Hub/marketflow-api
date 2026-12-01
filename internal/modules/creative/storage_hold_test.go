package creative

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent/creativeasset"
	"github.com/bengobox/marketflow-api/internal/ent/creativebrief"
	"github.com/bengobox/marketflow-api/internal/ent/creativeversion"
	"github.com/bengobox/marketflow-api/internal/ent/serviceconfig"
)

// Over the hold level video work waits; 0 turns the hold off; the reading is reused for a while.
func TestStorageHold(t *testing.T) {
	db := openDB(t)
	ctx := context.Background()
	t.Cleanup(func() {
		_, _ = db.ServiceConfig.Delete().Where(serviceconfig.ConfigKey(RenderHoldKey), serviceconfig.TenantIDIsNil()).Exec(ctx)
	})
	_, _ = db.ServiceConfig.Delete().Where(serviceconfig.ConfigKey(RenderHoldKey), serviceconfig.TenantIDIsNil()).Exec(ctx)
	now := time.Now()
	r := NewRenderer(db, "", "", zap.NewNop())
	r.nowFn = func() time.Time { return now }

	// A level of -1 byte: the hold is off.
	db.ServiceConfig.Create().SetConfigKey(RenderHoldKey).SetConfigValue("-1").ExecX(ctx)
	if r.storageFull(ctx) {
		t.Fatal("a level of 0 or less turns the hold off")
	}
	// The reading is kept for storageCheckEvery, then read again with the new level.
	_, _ = db.ServiceConfig.Update().Where(serviceconfig.ConfigKey(RenderHoldKey), serviceconfig.TenantIDIsNil()).SetConfigValue("0").Save(ctx)
	if r.storageFull(ctx) {
		t.Fatal("reading reused within the interval")
	}
	now = now.Add(storageCheckEvery + time.Second)
	_, _ = db.ServiceConfig.Update().Where(serviceconfig.ConfigKey(RenderHoldKey), serviceconfig.TenantIDIsNil()).SetConfigValue("1").Save(ctx)
	// One live file of 10 bytes is over a one-byte level.
	tid := uuid.New()
	db.Tenant.Create().SetID(tid).SetName("hold " + tid.String()).SetSlug("hold-" + tid.String()).ExecX(ctx)
	t.Cleanup(func() {
		_, _ = db.CreativeAsset.Delete().Where(creativeasset.TenantID(tid)).Exec(ctx)
		_, _ = db.CreativeVersion.Delete().Where(creativeversion.TenantID(tid)).Exec(ctx)
		_, _ = db.CreativeBrief.Delete().Where(creativebrief.TenantID(tid)).Exec(ctx)
		_ = db.Tenant.DeleteOneID(tid).Exec(ctx)
	})
	b := db.CreativeBrief.Create().SetTenantID(tid).SetTitle("t").SaveX(ctx)
	v := db.CreativeVersion.Create().SetTenantID(tid).SetBriefID(b.ID).SetVersionNo(1).SetKind(KindVideo).SetFormat("1080x1920").SetStatus(StatusReady).SaveX(ctx)
	db.CreativeAsset.Create().SetTenantID(tid).SetVersionID(v.ID).SetKind(AssetVideo).SetStorageKey("k/" + v.ID.String()).
		SetURL("https://media.example/x.mp4").SetBytes(10).ExecX(ctx)
	if !r.storageFull(ctx) {
		t.Fatal("over the level, video work must wait")
	}
}
