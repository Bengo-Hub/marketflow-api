package creative

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/Bengo-Hub/httpware/objectstore"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	enttenant "github.com/bengobox/marketflow-api/internal/ent/tenant"
	"github.com/bengobox/marketflow-api/internal/httpapi"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
)

// PoolAdmin lets the platform owner see the resource pools and store their files (platform owner
// only, mounted under /admin). A file goes through the shared optimiser: a picture through
// objectstore.Prepare (re-encoded, metadata stripped), a clip through Store.PutVideoFile with the
// default profile; the original is never kept.
type PoolAdmin struct {
	DB    *ent.Client
	Store *objectstore.Store
	// PlatformSlug is the platform owner's tenant, whose own pool is listed beside the shared one.
	PlatformSlug string
	Logger       *zap.Logger
	nowFn        func() time.Time
}

// maxPoolUpload caps one stored file as sent (a clip is optimised after).
const maxPoolUpload = 300 << 20

func (a *PoolAdmin) now() time.Time {
	if a.nowFn != nil {
		return a.nowFn()
	}
	return time.Now()
}

// pools are the shared Forever pool and the platform owner's own pool.
func (a *PoolAdmin) pools(ctx context.Context) []ResourcePool {
	out := []ResourcePool{FLPPool(ctx, a.DB), SharedPool(ctx, a.DB)}
	if a.PlatformSlug != "" {
		if t, err := a.DB.Tenant.Query().Where(enttenant.SlugEQ(a.PlatformSlug)).Only(ctx); err == nil {
			if p, ok := TenantPool(ctx, a.DB, t); ok {
				out = append(out, p)
			}
		}
	}
	return out
}

// List handles GET /api/v1/admin/resource-pools.
// @Summary The brand resource pools and which files are stored
// @Tags Admin
// @Produce json
// @Success 200 {array} ResourcePool
// @Security bearerAuth
// @Router /admin/resource-pools [get]
func (a *PoolAdmin) List(w http.ResponseWriter, r *http.Request) {
	httpapi.JSON(w, http.StatusOK, a.pools(r.Context()))
}

// StoreFile handles POST /api/v1/admin/resource-pools/{pool}/items/{id}/file (multipart "file").
// @Summary Store an optimised copy of a pool item's file
// @Tags Admin
// @Accept multipart/form-data
// @Produce json
// @Param pool path string true "flp, shared or the platform owner's slug"
// @Param id path string true "item id"
// @Success 200 {object} PoolFile
// @Security bearerAuth
// @Router /admin/resource-pools/{pool}/items/{id}/file [post]
func (a *PoolAdmin) StoreFile(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if a.Store == nil || !a.Store.Enabled() {
		httpapi.Error(w, http.StatusServiceUnavailable, "storage_unavailable", "file storage is not available", nil)
		return
	}
	poolName, id := chi.URLParam(r, "pool"), chi.URLParam(r, "id")
	var pool *ResourcePool
	for _, p := range a.pools(ctx) {
		if p.Name == poolName {
			pool = &p
			break
		}
	}
	if pool == nil {
		httpapi.Error(w, http.StatusNotFound, "pool_not_found", "no such resource pool", nil)
		return
	}
	var item *PoolItem
	for i := range pool.Items {
		if pool.Items[i].ID == id {
			item = &pool.Items[i]
		}
	}
	if item == nil {
		httpapi.Error(w, http.StatusNotFound, "item_not_found", "no such item in this pool", nil)
		return
	}
	httpapi.AllowSlowUpload(w, httpapi.UploadReadWindow)
	r.Body = http.MaxBytesReader(w, r.Body, maxPoolUpload+1<<20)
	file, _, err := r.FormFile("file")
	if err != nil {
		httpapi.Error(w, http.StatusBadRequest, "file_missing", "send the file as multipart field \"file\" (at most 300 MB)", nil)
		return
	}
	defer file.Close()
	stored, err := a.store(ctx, *pool, *item, file)
	if err != nil {
		var ue *objectstore.UploadError
		if errors.As(err, &ue) || errors.Is(err, errPoolKind) {
			httpapi.Error(w, http.StatusBadRequest, "file_refused", err.Error(), nil)
			return
		}
		if a.Logger != nil {
			a.Logger.Warn("resource pool file not stored", zap.String("pool", pool.Name), zap.String("item", item.ID), zap.Error(err))
		}
		httpapi.Error(w, http.StatusBadGateway, "store_failed", "the file could not be stored just now", nil)
		return
	}
	httpapi.JSON(w, http.StatusOK, stored)
}

var errPoolKind = errors.New("this item is a clip and needs an MP4 video, or a photo and needs a JPEG, PNG or WebP picture")

// store optimises and stores one file, then records it in the pool's files setting.
func (a *PoolAdmin) store(ctx context.Context, pool ResourcePool, item PoolItem, src io.Reader) (PoolFile, error) {
	tmp, err := os.CreateTemp("", "pool-upload-*")
	if err != nil {
		return PoolFile{}, err
	}
	defer os.Remove(tmp.Name())
	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(tmp, h), io.LimitReader(src, maxPoolUpload)); err != nil {
		tmp.Close()
		return PoolFile{}, err
	}
	tmp.Close()
	hash := hex.EncodeToString(h.Sum(nil))
	var file PoolFile
	if item.isClip() {
		head := make([]byte, 512)
		f, err := os.Open(tmp.Name())
		if err != nil {
			return PoolFile{}, err
		}
		n, _ := io.ReadFull(f, head)
		f.Close()
		if ct := http.DetectContentType(head[:n]); ct != "video/mp4" && !strings.Contains(string(head[:n]), "ftyp") {
			return PoolFile{}, errPoolKind
		}
		key, err := poolKey(a.Store, pool.Owner, item.Kind, item.ID, hash, ".mp4")
		if err != nil {
			return PoolFile{}, err
		}
		res, err := a.Store.PutVideoFile(ctx, key, tmp.Name(), objectstore.DefaultVideoProfile)
		if err != nil && res.Path == "" {
			return PoolFile{}, err
		}
		file = PoolFile{Key: key, Bytes: res.Size, ContentType: "video/mp4", SHA256: fileSHA256(res.Path)}
	} else {
		raw, err := os.ReadFile(tmp.Name())
		if err != nil {
			return PoolFile{}, err
		}
		up, err := objectstore.Prepare(raw, TypePoolImages)
		if err != nil {
			return PoolFile{}, err
		}
		if !strings.HasPrefix(up.ContentType, "image/") {
			return PoolFile{}, errPoolKind
		}
		key, err := poolKey(a.Store, pool.Owner, item.Kind, item.ID, hash, up.Ext)
		if err != nil {
			return PoolFile{}, err
		}
		if err := a.Store.Put(ctx, key, up.Data, up.ContentType); err != nil {
			return PoolFile{}, err
		}
		sum := sha256.Sum256(up.Data)
		file = PoolFile{Key: key, Bytes: int64(len(up.Data)), ContentType: up.ContentType, SHA256: hex.EncodeToString(sum[:])}
	}
	file.URL, file.StoredAt = a.Store.URL(file.Key), storedNow(a.now())
	pool.Files[item.ID] = file
	return file, a.saveFiles(ctx, pool)
}

// fileSHA256 is the hex SHA-256 of a file ("" when it cannot be read).
func fileSHA256(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return ""
	}
	return hex.EncodeToString(h.Sum(nil))
}

// saveFiles keeps the pool's files setting: the platform row for the shared pool, the owning
// tenant's row for a business's own pool.
func (a *PoolAdmin) saveFiles(ctx context.Context, pool ResourcePool) error {
	data, err := json.Marshal(pool.Files)
	if err != nil {
		return err
	}
	if pool.Name == SharedPoolName {
		return svcconfig.SetPlatform(ctx, a.DB, SharedPoolFilesKey, string(data),
			"Stored optimised files of the platform's shared resource pool, by item id (creative/resource_pool.go)")
	}
	if pool.Owner == uuid.Nil {
		return svcconfig.SetPlatform(ctx, a.DB, FLPResourcePoolFilesKey, string(data),
			"Stored optimised files of the shared Forever resource pool, by item id (creative/resource_pool.go)")
	}
	return svcconfig.SetTenant(ctx, a.DB, pool.Owner, ResourcePoolFilesKey, string(data),
		"Stored optimised files of this business's resource pool, by item id (creative/resource_pool.go)")
}
