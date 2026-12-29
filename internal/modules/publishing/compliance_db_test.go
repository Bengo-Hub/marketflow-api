package publishing

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/connectedaccount"
	"github.com/bengobox/marketflow-api/internal/ent/creativeasset"
	"github.com/bengobox/marketflow-api/internal/ent/publishjob"
	"github.com/bengobox/marketflow-api/internal/platform/compliance"
)

// captionGate doubts "best" until a reason comes with it, and remembers what it read.
type captionGate struct {
	read    []string
	version uuid.UUID
	err     error
}

func (c *captionGate) check(_ context.Context, _, versionID uuid.UUID, _ *uuid.UUID, caption, reason string) error {
	c.read, c.version = append(c.read, caption), versionID
	if c.err != nil {
		return c.err
	}
	if strings.Contains(caption, "best") && reason == "" {
		return &compliance.Refusal{MayOverride: true, Verdict: compliance.Verdict{Status: compliance.StatusQuality,
			Findings: []compliance.Finding{{Class: "proof", Line: "caption", Quote: "best", Reason: "Nothing backs it."}}}}
	}
	return nil
}

// A new post's caption is read before anything is charged or written, and the person's reason lets
// a doubt through.
func TestScheduleReadsTheCaption(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	tenant, version := seedVideo(t, db)
	t.Cleanup(func() { _, _ = db.PublishJob.Delete().Where(publishjob.TenantIDEQ(tenant)).Exec(ctx) })
	db.CreativeVersion.UpdateOneID(version).SetStatus("approved").SetMetadata(map[string]any{"source": "upload"}).ExecX(ctx)
	asset := db.CreativeAsset.Query().Where(creativeasset.VersionIDEQ(version)).OnlyX(ctx)
	account := db.ConnectedAccount.Query().Where(connectedaccount.TenantIDEQ(tenant)).OnlyX(ctx)
	gate, log := &captionGate{}, &chargeLog{}
	h := &Handler{Store: &EntStore{DB: db}, Logger: zap.NewNop(), CheckCaption: gate.check, UploadCharge: &UploadCharge{DB: db,
		HasFeature: func(context.Context, string, string) bool { return false },
		Balance:    func(context.Context, uuid.UUID) (int, bool) { return 5, true },
		Charge:     log.charge}}
	body := map[string]any{"asset_id": asset.ID.String(), "connected_account_ids": []string{account.ID.String()}, "caption": "The best butter"}

	code, out := schedule(h, tenant, body)
	if code != http.StatusConflict || out["code"] != "compliance_review" || gate.version != version {
		t.Fatalf("a doubt: %d %v", code, out)
	}
	if d, _ := out["details"].(map[string]any); d["may_override"] != true || len(d["findings"].([]any)) != 1 {
		t.Fatalf("details %v", out["details"])
	}
	gate.err = compliance.ErrUnavailable
	if code, out := schedule(h, tenant, body); code != http.StatusServiceUnavailable || out["code"] != "compliance_unavailable" {
		t.Fatalf("no answer: %d %v", code, out)
	}
	if n := db.PublishJob.Query().Where(publishjob.TenantIDEQ(tenant)).CountX(ctx); n != 0 || len(log.keys) != 0 {
		t.Fatalf("refused, yet %d posts and charges %v", n, log.keys)
	}
	gate.err = nil
	body["override_reason"] = "We won the award"
	if code, out := schedule(h, tenant, body); code != http.StatusCreated || len(log.keys) != 1 {
		t.Fatalf("with a reason: %d %v, charges %v", code, out, log.keys)
	}
}

func TestUpdateReadsOnlyANewCaption(t *testing.T) {
	db := openTestDB(t)
	gate := &captionGate{}
	h := &Handler{Store: &EntStore{DB: db}, Logger: zap.NewNop(), CheckCaption: gate.check}
	first := seedJob(t, db, StatusPending, time.Now().Add(time.Hour).Truncate(time.Second))
	job := sibling(t, db, first, Facebook, StatusPending, "The best butter", time.Now().Add(time.Hour))
	path := "/jobs/" + job.ID.String()

	// A post scheduled before the gate keeps its words; saving them again reads nothing.
	if code, out := crudCall(h, job.TenantID, http.MethodPatch, path, `{"caption":"The best butter"}`); code != http.StatusOK || len(gate.read) != 0 {
		t.Fatalf("same words: %d %v, read %v", code, out, gate.read)
	}
	if code, out := crudCall(h, job.TenantID, http.MethodPatch, path, `{"caption":"Our best butter"}`); code != http.StatusConflict || out["code"] != "compliance_review" {
		t.Fatalf("a doubt: %d %v", code, out)
	}
	if got := db.PublishJob.GetX(context.Background(), job.ID); got.Caption != "The best butter" {
		t.Fatalf("refused, yet saved %q", got.Caption)
	}
	if code, out := crudCall(h, job.TenantID, http.MethodPatch, path, `{"caption":"Our best butter","override_reason":"We won"}`); code != http.StatusOK || out["caption"] != "Our best butter" {
		t.Fatalf("with a reason: %d %v", code, out)
	}
	// Another business's post, and one that has started, are answered as before and read nothing.
	gate.read = nil
	if code, _ := crudCall(h, uuid.New(), http.MethodPatch, path, `{"caption":"x"}`); code != http.StatusNotFound || len(gate.read) != 0 {
		t.Fatalf("another business: %d, read %v", code, gate.read)
	}
	done := seedJob(t, db, StatusPublished, time.Now().Add(-time.Hour).Truncate(time.Second))
	if code, _ := crudCall(h, done.TenantID, http.MethodPatch, "/jobs/"+done.ID.String(), `{"caption":"x"}`); code != http.StatusConflict || len(gate.read) != 0 {
		t.Fatalf("published: %d, read %v", code, gate.read)
	}
}

// From WhatsApp the ad and its caption are read before the credits are taken; the person is sent to
// the Studio with the reason.
func TestWhatsAppReadsBeforeItCharges(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	tenant, version := seedVideo(t, db)
	db.CreativeVersion.UpdateOneID(version).SetMetadata(map[string]any{"source": "upload"}).ExecX(ctx)
	user := uuid.New()
	gate, log := &captionGate{}, &chargeLog{}
	var words error
	h := &Handler{Store: &EntStore{DB: db}, Logger: zap.NewNop(), CheckCaption: gate.check,
		UploadCharge: &UploadCharge{DB: db, HasFeature: func(context.Context, string, string) bool { return false },
			Balance: func(context.Context, uuid.UUID) (int, bool) { return 5, true }, Charge: log.charge},
		WhatsApp: WhatsAppPublishDeps{
			IsApprover:  func(context.Context, uuid.UUID, uuid.UUID) bool { return true },
			NeedsReview: func(*ent.CreativeVersion) []string { return nil },
			Check:       func(context.Context, uuid.UUID, uuid.UUID, uuid.UUID) error { return words },
			Approve: func(ctx context.Context, _, vid, _ uuid.UUID) error {
				return db.CreativeVersion.UpdateOneID(vid).SetStatus("approved").Exec(ctx)
			}}}
	body := map[string]any{"tenant_id": tenant.String(), "version_id": version.String(), "user_id": user.String(), "run_id": "r"}

	words = &compliance.Refusal{Verdict: compliance.Verdict{Status: compliance.StatusBlocked,
		Findings: []compliance.Finding{{Reason: "It promises a cure.", Quote: "cure", Blocks: true}}}}
	if code, out := osTurnPublish(h, body); code != http.StatusConflict || out["code"] != "needs_review" || !strings.Contains(out["error"].(string), "promises a cure") {
		t.Fatalf("a breach: %d %v", code, out)
	}
	words = compliance.ErrUnavailable
	if code, out := osTurnPublish(h, body); code != http.StatusConflict || out["code"] != "needs_review" {
		t.Fatalf("no answer: %d %v", code, out)
	}
	if len(log.keys) != 0 || db.CreativeVersion.GetX(ctx, version).Status != "ready" {
		t.Fatalf("refused, yet charged %v", log.keys)
	}
	words = nil
	if code, out := osTurnPublish(h, body); code != http.StatusOK || len(gate.read) != 1 || len(log.keys) != 1 {
		t.Fatalf("clean: %d %v, read %v, charged %v", code, out, gate.read, log.keys)
	}
}
