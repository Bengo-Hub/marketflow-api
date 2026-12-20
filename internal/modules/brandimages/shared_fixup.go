package brandimages

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"entgo.io/ent/dialect/sql"
	"entgo.io/ent/dialect/sql/sqljson"
	"github.com/Bengo-Hub/httpware/objectstore"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent/creativeversion"
	enttenant "github.com/bengobox/marketflow-api/internal/ent/tenant"
	"github.com/bengobox/marketflow-api/internal/httpapi"
)

// The one-off fixup (owner, 2026-12-04): Brand images stored before shared files were linked may
// hold a copy of a shared file. Such an entry becomes a link to the shared file and its copy is
// deleted, unless an ad still names the copy's key (brand_image_keys on a version): then it stays as
// it is. Run it dry first: the report counts what would change.

// LinkSharedReport is what one fixup run found (and, when applied, changed).
type LinkSharedReport struct {
	DryRun   bool  `json:"dry_run"`
	Tenants  int   `json:"tenants"`
	Checked  int   `json:"checked"`
	BySource int   `json:"by_source"`
	ByBytes  int   `json:"by_bytes"`
	InUse    int   `json:"in_use"`
	Linked   int   `json:"linked"`
	Deleted  int   `json:"objects_deleted"`
	Freed    int64 `json:"bytes_freed"`
}

// LinkSharedCopies runs the fixup over every tenant; apply false only counts.
func (s *Service) LinkSharedCopies(ctx context.Context, apply bool) (LinkSharedReport, error) {
	rep := LinkSharedReport{DryRun: !apply}
	if s.shared == nil {
		return rep, nil
	}
	tenants, err := s.db.Tenant.Query().All(ctx)
	if err != nil {
		return rep, err
	}
	for _, t := range tenants {
		imgs := Read(t.Metadata)
		if len(imgs) == 0 {
			continue
		}
		rep.Tenants++
		for _, img := range imgs {
			if img.Shared != "" || !Owned(img.Key, t.ID) {
				continue
			}
			rep.Checked++
			sf, ok := s.sharedFor(ctx, img.Source, nil)
			if ok {
				rep.BySource++
			} else if s.store.Enabled() {
				if data, _, gerr := s.store.Get(ctx, img.Key); gerr == nil {
					if sf, ok = s.sharedFor(ctx, "", data); ok {
						rep.ByBytes++
					}
				}
			}
			if !ok {
				continue
			}
			if s.keyInUse(ctx, t.ID, img.Key) {
				rep.InUse++
				continue
			}
			if !apply {
				rep.Linked++
				rep.Freed += int64(img.Bytes)
				continue
			}
			n, err := s.relinkEntry(ctx, t.ID, img, sf)
			if err != nil {
				return rep, err
			}
			if n == 0 {
				continue // changed meanwhile (deleted or relinked): left as it is
			}
			rep.Linked++
			if s.keyListed(ctx, img.Key) {
				continue // never delete a file another entry still points to
			}
			if s.store.Enabled() {
				if err := s.store.Delete(ctx, img.Key); err == nil || errors.Is(err, objectstore.ErrNotFound) {
					rep.Deleted++
					rep.Freed += int64(img.Bytes)
				} else {
					s.logger.Warn("shared copy not deleted; queued for retry", zap.String("key", img.Key), zap.Error(err))
					s.rememberOrphan(ctx, t.ID, img.Key)
				}
			}
		}
	}
	return rep, nil
}

// keyInUse reports whether one of the tenant's ads names the key in its brand_image_keys.
func (s *Service) keyInUse(ctx context.Context, tenantID uuid.UUID, key string) bool {
	n, err := s.db.CreativeVersion.Query().Where(creativeversion.TenantIDEQ(tenantID), func(sel *sql.Selector) {
		sel.Where(sqljson.ValueContains(creativeversion.FieldMetadata, key, sqljson.Path("brand_image_keys")))
	}).Count(ctx)
	return err != nil || n > 0 // unknown counts as in use: never delete on a failed read
}

// keyListed reports whether any tenant's Brand images still list the key.
func (s *Service) keyListed(ctx context.Context, key string) bool {
	probe, _ := json.Marshal([]map[string]string{{"key": key}})
	n, err := s.db.Tenant.Query().Where(func(sel *sql.Selector) {
		sel.Where(sql.P(func(b *sql.Builder) {
			b.WriteString("COALESCE(" + sel.C(enttenant.FieldMetadata) + "->'" + MetadataKey + "', '[]'::jsonb) @> ")
			b.Arg(string(probe))
			b.WriteString("::jsonb")
		}))
	}).Count(ctx)
	return err != nil || n > 0
}

// relinkEntry turns one entry into a link in a single UPDATE, only while it still has its old key.
func (s *Service) relinkEntry(ctx context.Context, tenantID uuid.UUID, img Image, sf SharedFile) (int, error) {
	patch, _ := json.Marshal(map[string]any{"key": sf.URL, "shared": sf.Source, "bytes": 0})
	probe, _ := json.Marshal([]map[string]string{{"id": img.ID, "key": img.Key}})
	col := enttenant.FieldMetadata
	return s.db.Tenant.Update().
		Where(enttenant.ID(tenantID), func(sel *sql.Selector) {
			sel.Where(sql.P(func(b *sql.Builder) {
				b.WriteString("COALESCE(" + sel.C(col) + "->'" + MetadataKey + "', '[]'::jsonb) @> ")
				b.Arg(string(probe))
				b.WriteString("::jsonb")
			}))
		}).
		Modify(func(u *sql.UpdateBuilder) {
			u.Set(col, sql.ExprFunc(func(b *sql.Builder) {
				b.WriteString("jsonb_set(" + col + ", '{" + MetadataKey + "}', (SELECT jsonb_agg(CASE WHEN e->>'id' = ")
				b.Arg(img.ID)
				b.WriteString(" AND e->>'key' = ")
				b.Arg(img.Key)
				b.WriteString(" THEN e || ")
				b.Arg(string(patch))
				b.WriteString("::jsonb ELSE e END) FROM jsonb_array_elements(" + col + "->'" + MetadataKey + "') AS e))")
			}))
		}).
		Save(ctx)
}

// LinkSharedHandler handles POST /api/v1/admin/brand-images/link-shared (platform owner); it is a
// dry run unless ?dry_run=false.
// @Summary Turn stored copies of shared files into links (dry run by default)
// @Tags Admin
// @Produce json
// @Param dry_run query bool false "false applies the change"
// @Success 200 {object} LinkSharedReport
// @Security bearerAuth
// @Router /admin/brand-images/link-shared [post]
func (s *Service) LinkSharedHandler(w http.ResponseWriter, r *http.Request) {
	httpapi.AllowLongWork(w, 10*time.Minute)
	apply := r.URL.Query().Get("dry_run") == "false"
	rep, err := s.LinkSharedCopies(r.Context(), apply)
	if err != nil {
		s.logger.Warn("shared copies fixup stopped", zap.Error(err))
		httpapi.Error(w, http.StatusInternalServerError, "fixup_failed", "the fixup stopped; nothing after the error was changed", map[string]any{"report": rep})
		return
	}
	httpapi.JSON(w, http.StatusOK, rep)
}
