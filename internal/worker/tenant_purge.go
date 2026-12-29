package worker

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	eventslib "github.com/Bengo-Hub/shared-events"
	"github.com/google/uuid"
	"github.com/nats-io/nats.go/jetstream"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/modules/brandimages"
)

// purgeFilesFor bounds the deletion of a business's stored files, so slow storage cannot keep its
// rows from going.
const purgeFilesFor = 5 * time.Minute

// fileStore is what the purge needs of the object storage (objectstore.Store).
type fileStore interface {
	Enabled() bool
	Delete(ctx context.Context, ref string) error
}

// TenantPurgeHandler deletes everything MarketFlow holds of a business on a confirmed tenant.purge:
// its stored files while the rows still name them, then every row. The list of tables comes from the
// database (shared-events TenantPurger), so a table added later is never forgotten; the list kept by
// hand before missed the connected accounts and the publishing jobs. The event waits on the tenant
// stream while the worker is away, and a failed purge is tried again. Doing it twice is harmless.
type TenantPurgeHandler struct {
	db     *sql.DB
	files  fileStore
	alert  func(ctx context.Context, subject, text, kind, key string)
	logger *zap.Logger
}

// NewTenantPurgeHandler builds the handler. files may be off, and alert may be nil.
func NewTenantPurgeHandler(db *sql.DB, files fileStore, alert func(ctx context.Context, subject, text, kind, key string), logger *zap.Logger) *TenantPurgeHandler {
	return &TenantPurgeHandler{db: db, files: files, alert: alert, logger: logger.Named("tenant-purge")}
}

func (h *TenantPurgeHandler) Subject() string { return eventslib.TenantPurgeSubject }
func (h *TenantPurgeHandler) Durable() string { return "marketflow-tenant-purge" }

func (h *TenantPurgeHandler) Handle(ctx context.Context, msg jetstream.Msg) error {
	evt, err := eventslib.FromJSON(msg.Data())
	if err != nil {
		return dropPoison(h.logger, msg, "unreadable tenant purge", err)
	}
	tenantID, reason, ok := eventslib.ConfirmedTenantPurge(evt)
	if !ok {
		h.logger.Warn("not a confirmed purge, nothing deleted", zap.String("tenant_id", tenantID.String()), zap.String("reason", reason))
		return nil
	}
	if h.db == nil {
		return errors.New("tenant purge needs a database")
	}
	files, left, err := h.deleteFiles(ctx, tenantID)
	if err != nil {
		return fmt.Errorf("list the files: %w", err)
	}
	rows, err := h.deleteRows(ctx, tenantID)
	if err != nil {
		return err
	}
	h.logger.Warn("everything of a business deleted", zap.String("tenant_id", tenantID.String()), zap.String("reason", reason),
		zap.Int64("rows", rows), zap.Int("files", files), zap.Int("files_left", left))
	if left > 0 && h.alert != nil {
		h.alert(ctx, "MarketFlow: files of a deleted business are still stored",
			fmt.Sprintf("Business %s was deleted, but %d of its files could not be removed from storage. Its rows are gone, so the files have to be removed in the storage itself, under the folder with that id.", tenantID, left),
			"tenant-purge-files", tenantID.String())
	}
	return nil
}

// OnFinalFailure tells the platform team that a deleted business still has data here.
func (h *TenantPurgeHandler) OnFinalFailure(ctx context.Context, msg jetstream.Msg) {
	evt, err := eventslib.FromJSON(msg.Data())
	if err != nil || h.alert == nil {
		return
	}
	if tenantID, _, ok := eventslib.ConfirmedTenantPurge(evt); ok {
		h.alert(ctx, "MarketFlow: a deleted business still has data",
			fmt.Sprintf("The data of business %s could not be deleted from MarketFlow after several attempts. Send the delete again once the cause in the worker's log is fixed.", tenantID),
			"tenant-purge-failed", tenantID.String())
	}
}

// purgeFileKeys are the stored files the business's rows name: Studio media, brand pictures and
// testimonial uploads.
const purgeFileKeys = `
	SELECT storage_key FROM creative_assets WHERE tenant_id = $1 AND purged_at IS NULL
	UNION
	SELECT metadata->>'media_key' FROM testimonials WHERE tenant_id = $1 AND jsonb_typeof(metadata) = 'object'
	UNION
	SELECT i->>'key' FROM tenants t
		CROSS JOIN LATERAL jsonb_array_elements(CASE WHEN jsonb_typeof(t.metadata->'` + brandimages.MetadataKey + `') = 'array'
			THEN t.metadata->'` + brandimages.MetadataKey + `' ELSE '[]'::jsonb END) i
		WHERE t.id = $1`

// deleteFiles removes the business's own files and answers how many went and how many are left. A
// file in another business's folder (a shared video, a shared picture) is not its own and stays.
func (h *TenantPurgeHandler) deleteFiles(ctx context.Context, tenantID uuid.UUID) (gone, left int, err error) {
	if h.files == nil || !h.files.Enabled() {
		return 0, 0, nil
	}
	ctx, cancel := context.WithTimeout(ctx, purgeFilesFor)
	defer cancel()
	keys, err := h.fileKeys(ctx, tenantID)
	if err != nil {
		return 0, 0, err // the rows stay, so the next try still knows the files
	}
	for _, key := range keys {
		if !strings.Contains(key, "/"+tenantID.String()+"/") {
			continue
		}
		if err := h.files.Delete(ctx, key); err != nil {
			left++
			h.logger.Warn("file of a deleted business not removed", zap.String("key", key), zap.Error(err))
			continue
		}
		gone++
	}
	return gone, left, nil
}

func (h *TenantPurgeHandler) fileKeys(ctx context.Context, tenantID uuid.UUID) ([]string, error) {
	rows, err := h.db.QueryContext(ctx, purgeFileKeys, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var key sql.NullString
		if err := rows.Scan(&key); err != nil {
			return nil, err
		}
		if key.String != "" {
			out = append(out, key.String)
		}
	}
	return out, rows.Err()
}

// purgeFirst are the rows that belong to the business without a tenant_id of their own: its roles'
// permissions, its video shares, and the people only it knows. A person another business has a
// contact for stays.
var purgeFirst = []string{
	`DELETE FROM role_permissions WHERE role_id IN (SELECT id FROM marketflow_roles WHERE tenant_id = $1)`,
	`DELETE FROM creative_shares WHERE source_tenant_id = $1 OR target_tenant_id = $1`,
	`DELETE FROM persons p WHERE EXISTS (SELECT 1 FROM contacts c WHERE c.person_id = p.id AND c.tenant_id = $1)
		AND NOT EXISTS (SELECT 1 FROM contacts c WHERE c.person_id = p.id AND c.tenant_id <> $1)`,
}

func (h *TenantPurgeHandler) deleteRows(ctx context.Context, tenantID uuid.UUID) (int64, error) {
	var total int64
	for _, q := range purgeFirst {
		res, err := h.db.ExecContext(ctx, q, tenantID)
		if err != nil {
			return total, fmt.Errorf("tenant purge: %w", err)
		}
		n, _ := res.RowsAffected()
		total += n
	}
	n, err := (&eventslib.TenantPurger{DB: h.db, Log: h.logger, Service: "marketflow"}).Purge(ctx, tenantID)
	return total + n, err
}
