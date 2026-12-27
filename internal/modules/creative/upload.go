package creative

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"entgo.io/ent/dialect/sql"
	"entgo.io/ent/dialect/sql/sqljson"
	"github.com/Bengo-Hub/httpware/objectstore"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/creativeasset"
	"github.com/bengobox/marketflow-api/internal/ent/creativeversion"
	"github.com/bengobox/marketflow-api/internal/httpapi"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
)

// An owner's own video (owner 2026-11-30): the browser sends it straight to the bucket
// (httpware video-sources, up to 1 GB, presigned PUT or multipart), marketflow-ai encodes it
// once the way video sites deliver (a media job of the version, settled by SettleJob like any
// render) and deletes the original as soon as the copy is stored. The result is a video version
// in the Studio, so it is posted, boosted, used as an ad scene or as a testimonial like any
// other. Uploading and encoding cost no credits. A premade poster picture takes the same route
// to a poster version (poster_upload.go). Posting an upload costs AI credits per platform on a plan
// that does not include it, and its files are deleted once every post is out (owner, 2026-12-05;
// publishing/upload_charge.go and after_use.go).
const (
	// StatusUploading is a version whose file the browser is still sending.
	StatusUploading = "uploading"
	// SourceUpload marks a version made from an uploaded video (metadata.source).
	SourceUpload = "upload"
	// uploadSinglePutMax: up to this size one presigned PUT; above it, multipart.
	uploadSinglePutMax = 100 << 20
	// uploadPartSize is each multipart part (S3 and R2 need at least 5 MB but the last).
	uploadPartSize = 16 << 20
	// uploadLinkTTL is how long the upload links work.
	uploadLinkTTL = time.Hour
	// uploadSourceTTL is how long marketflow-ai's read link for the original works (queue, retries).
	uploadSourceTTL = 3 * time.Hour
)

// UploadUses are what an uploaded video is for; it is a video version either way, and the use
// only says where the Studio offers it first.
// "scene" and "remix" are short clips from a phone or laptop (clip_upload.go).
var UploadUses = map[string]bool{"post": true, "scene": true, "testimonial": true, "remix": true}

// UploadInput starts an upload. Width and Height are the video's shown size, read by the browser
// before sending, so the version gets its shape at once.
type UploadInput struct {
	Title       string `json:"title"`
	Filename    string `json:"filename"`
	ContentType string `json:"content_type"`
	Size        int64  `json:"size"`
	Width       int    `json:"width"`
	Height      int    `json:"height"`
	Use         string `json:"use"`
	// DurationMs is the length the browser read; a short clip (scene, remix) must give it.
	DurationMs int `json:"duration_ms"`
}

// UploadTicket is where the browser sends the file: one PUT (URL), or the parts of a multipart
// upload (UploadID, PartURLs, each PartSize bytes but the last).
type UploadTicket struct {
	VersionID string `json:"version_id"`
	BriefID   string `json:"brief_id"`
	URL       string `json:"url,omitempty"`
	// Headers go with the single PUT exactly as given: they are part of its signature (the
	// content type and the cache rule), and the bucket refuses the PUT without them.
	Headers  map[string]string `json:"headers,omitempty"`
	UploadID string            `json:"upload_id,omitempty"`
	PartURLs []string          `json:"part_urls,omitempty"`
	PartSize int64             `json:"part_size,omitempty"`
}

// UploadPart is one uploaded part and the ETag its PUT answered.
type UploadPart struct {
	Number int    `json:"number"`
	ETag   string `json:"etag"`
}

// WithUploads gives the service the bucket for direct uploads; nil turns uploads off.
func (s *Service) WithUploads(store *objectstore.Store) *Service {
	s.uploads = store
	return s
}

// formatFor is the version format nearest a video's shape.
func formatFor(w, h int) string {
	if w <= 0 || h <= 0 {
		return "1080x1920"
	}
	ratio := float64(w) / float64(h)
	best, bestDiff := "1080x1920", math.MaxFloat64
	for f, r := range map[string]float64{"1920x1080": 16.0 / 9, "1080x1080": 1, "1080x1350": 4.0 / 5, "1080x1920": 9.0 / 16} {
		if d := math.Abs(math.Log(ratio / r)); d < bestDiff {
			best, bestDiff = f, d
		}
	}
	return best
}

// StartUpload makes the upload's brief and version (status uploading) and the links to send the
// file to.
func (s *Service) StartUpload(ctx context.Context, tenantID uuid.UUID, createdBy *uuid.UUID, in UploadInput) (*UploadTicket, error) {
	if s.uploads == nil || !s.uploads.Enabled() {
		return nil, fmt.Errorf("%w: uploads need the file store", ErrFilesUnavailable)
	}
	in.Title = strings.TrimSpace(in.Title)
	if in.Title == "" {
		in.Title = strings.TrimSuffix(filepath.Base(in.Filename), filepath.Ext(in.Filename))
	}
	if in.Title == "" || len([]rune(in.Title)) > 160 {
		return nil, fmt.Errorf("%w: a title of 1 to 160 characters is needed", ErrInvalid)
	}
	// A premade poster (owner, 2026-12-05) is a picture uploaded to post (poster_upload.go).
	if isImageUpload(in.ContentType) {
		return s.startPosterUpload(ctx, tenantID, createdBy, in)
	}
	if !strings.HasPrefix(in.ContentType, "video/") {
		return nil, fmt.Errorf("%w: upload a video or a poster picture (JPEG, PNG or WebP)", ErrInvalid)
	}
	mt, ok := objectstore.Lookup(objectstore.TypeVideoSources)
	if !ok {
		return nil, fmt.Errorf("%w: uploads are not set up", ErrFilesUnavailable)
	}
	if in.Size <= 0 || in.Size > mt.MaxBytes {
		return nil, fmt.Errorf("%w: a video of up to %d MB can be uploaded", ErrInvalid, mt.MaxBytes>>20)
	}
	if in.Use == "" {
		in.Use = "post"
	}
	if !UploadUses[in.Use] {
		return nil, fmt.Errorf("%w: use must be post, scene, testimonial or remix", ErrInvalid)
	}
	var clip *ClipRules
	if isClipUse(in.Use) {
		rules, err := s.checkClip(ctx, tenantID, &in)
		if err != nil {
			return nil, err
		}
		clip = &rules
	}
	ext := strings.ToLower(filepath.Ext(in.Filename))
	if ext == "" {
		ext = ".mp4"
	}
	key, err := s.uploads.NewKey(objectstore.Owner{TenantID: tenantID.String()}, objectstore.TypeVideoSources, ext)
	if err != nil {
		return nil, err
	}
	ticket := &UploadTicket{}
	meta := map[string]any{"source": SourceUpload, "source_key": key, "use": in.Use, "source_bytes": in.Size}
	if clip != nil {
		meta["max_seconds"] = clip.MaxSeconds // the transcode refuses a longer clip
	}
	if in.Size <= uploadSinglePutMax {
		up, err := s.uploads.UploadURL(ctx, key, in.ContentType, uploadLinkTTL)
		if err != nil {
			return nil, err
		}
		ticket.URL, ticket.Headers = up.URL, up.Headers
	} else {
		id, err := s.uploads.CreateMultipart(ctx, key, in.ContentType)
		if err != nil {
			return nil, err
		}
		parts := int((in.Size + uploadPartSize - 1) / uploadPartSize)
		for i := 1; i <= parts; i++ {
			u, err := s.uploads.PartURL(key, id, i, uploadLinkTTL)
			if err != nil {
				_ = s.uploads.AbortMultipart(ctx, key, id)
				return nil, err
			}
			ticket.PartURLs = append(ticket.PartURLs, u)
		}
		ticket.UploadID, ticket.PartSize = id, uploadPartSize
		meta["upload_id"] = id
	}
	b, err := s.db.CreativeBrief.Create().SetTenantID(tenantID).SetTitle(in.Title).SetNillableCreatedBy(createdBy).
		SetMetadata(map[string]any{"source": SourceUpload, "use": in.Use}).Save(ctx)
	if err != nil {
		return nil, err
	}
	v, err := s.db.CreativeVersion.Create().SetTenantID(tenantID).SetBriefID(b.ID).SetVersionNo(1).
		SetKind(KindVideo).SetTier("standard").SetFormat(formatFor(in.Width, in.Height)).
		SetStatus(StatusUploading).SetCopy(map[string]any{}).SetMetadata(meta).Save(ctx)
	if err != nil {
		return nil, err
	}
	ticket.VersionID, ticket.BriefID = v.ID.String(), b.ID.String()
	return ticket, nil
}

// videoRefused is the sentence a failed video upload shows: what was wrong with the file, and what
// to do about it.
func videoRefused(err error) string {
	return "this video cannot be used: " + err.Error() + ". Save it as an MP4 or MOV file and upload it again"
}

// CompleteUpload checks the sent file and queues its encode. A file that is not a video, or is
// too big, is deleted and the version fails with the reason.
func (s *Service) CompleteUpload(ctx context.Context, tenantID, versionID uuid.UUID, parts []UploadPart) (*ent.CreativeVersion, error) {
	if s.uploads == nil || !s.uploads.Enabled() {
		return nil, fmt.Errorf("%w: uploads need the file store", ErrFilesUnavailable)
	}
	v, err := s.db.CreativeVersion.Query().
		Where(creativeversion.ID(versionID), creativeversion.TenantID(tenantID), creativeversion.StatusEQ(StatusUploading)).
		Only(ctx)
	if err != nil {
		return nil, err
	}
	if v.Kind == KindPoster {
		return s.completePosterUpload(ctx, v)
	}
	key := str(v.Metadata["source_key"])
	if id := str(v.Metadata["upload_id"]); id != "" {
		ps := make([]objectstore.Part, 0, len(parts))
		for _, p := range parts {
			ps = append(ps, objectstore.Part{Number: p.Number, ETag: p.ETag})
		}
		if err := s.uploads.CompleteMultipart(ctx, key, id, ps); err != nil {
			return nil, fmt.Errorf("%w: the upload is incomplete; send it again (%v)", ErrInvalid, err)
		}
	}
	meta := copyMap(v.Metadata)
	delete(meta, "upload_id")
	u := s.db.CreativeVersion.Update().Where(creativeversion.ID(v.ID), creativeversion.StatusEQ(StatusUploading))
	// VerifyUpload deletes a file that breaks the type's rules. Any other error is the file store
	// itself: the version keeps waiting for its file, so the same call can be sent again.
	info, err := s.uploads.VerifyUpload(ctx, key)
	if err != nil {
		s.logger.Warn("uploaded video not accepted", zap.String("version_id", v.ID.String()), zap.String("tenant_id", tenantID.String()), zap.Error(err))
		if !objectstore.IsUploadError(err) {
			// The parts are joined already, so the next try must not join them again.
			if _, uerr := u.SetMetadata(meta).Save(ctx); uerr != nil {
				return nil, uerr
			}
			return nil, fmt.Errorf("%w: the video could not be checked right now, try again", ErrFilesUnavailable)
		}
		reason := videoRefused(err)
		if _, uerr := u.SetStatus(StatusFailed).SetError(reason).SetMetadata(meta).Save(ctx); uerr != nil {
			return nil, uerr
		}
		return nil, fmt.Errorf("%w: %s", ErrInvalid, reason)
	}
	meta["source_bytes"] = info.Size
	if _, err := u.SetStatus(StatusQueued).SetMetadata(meta).Save(ctx); err != nil {
		return nil, err
	}
	return s.db.CreativeVersion.Get(ctx, v.ID)
}

// uploadAbandonAfter is how long a version may wait for its file before it is given up.
const uploadAbandonAfter = 24 * time.Hour

// expireUploads fails versions whose file never arrived (the browser closed mid-upload). The
// bucket's lifecycle rule removes a half-sent original from video-sources later. One indexed
// update a tick (status is indexed with the tenant and the time).
func (r *Renderer) expireUploads(ctx context.Context) {
	n, err := r.db.CreativeVersion.Update().
		Where(creativeversion.StatusEQ(StatusUploading), creativeversion.UpdatedAtLT(r.nowFn().Add(-uploadAbandonAfter))).
		SetStatus(StatusFailed).SetError("the upload never finished; upload the video again").
		Save(ctx)
	if err != nil {
		r.logger.Warn("abandoned uploads not expired", zap.Error(err))
	} else if n > 0 {
		r.logger.Info("abandoned uploads expired", zap.Int("versions", n))
	}
}

// UploadedVideo is a finished upload: the compressed video a person can add to an ad's scenes or
// a testimonial.
type UploadedVideo struct {
	VersionID  string    `json:"version_id"`
	BriefID    string    `json:"brief_id"`
	Title      string    `json:"title"`
	Use        string    `json:"use"`
	URL        string    `json:"url"`
	Width      int       `json:"width"`
	Height     int       `json:"height"`
	DurationMs int       `json:"duration_ms"`
	Bytes      int64     `json:"bytes"`
	CreatedAt  time.Time `json:"created_at"`
}

// uploadsListMax bounds the list (newest first).
const uploadsListMax = 50

// ListUploads is the business's finished uploads, newest first; use filters by what each was
// uploaded for ("" for all). One query on the tenant's video versions with their video file.
func (s *Service) ListUploads(ctx context.Context, tenantID uuid.UUID, use string) ([]UploadedVideo, error) {
	q := s.db.CreativeVersion.Query().
		Where(creativeversion.TenantID(tenantID), creativeversion.KindEQ(KindVideo),
			creativeversion.StatusIn(StatusReady, "approved"),
			func(sel *sql.Selector) {
				sel.Where(sqljson.ValueEQ(creativeversion.FieldMetadata, SourceUpload, sqljson.Path("source")))
				if use != "" {
					sel.Where(sqljson.ValueEQ(creativeversion.FieldMetadata, use, sqljson.Path("use")))
				}
			}).
		WithBrief().
		WithAssets(func(aq *ent.CreativeAssetQuery) {
			aq.Where(creativeasset.KindEQ(AssetVideo), creativeasset.PurgedAtIsNil())
		}).
		Order(ent.Desc(creativeversion.FieldCreatedAt)).
		Limit(uploadsListMax)
	vs, err := q.All(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]UploadedVideo, 0, len(vs))
	for _, v := range vs {
		if len(v.Edges.Assets) == 0 {
			continue // its file is gone
		}
		a := v.Edges.Assets[0]
		u := UploadedVideo{VersionID: v.ID.String(), BriefID: v.BriefID.String(), Use: str(v.Metadata["use"]),
			URL: a.URL, Width: a.Width, Height: a.Height, DurationMs: a.DurationMs, Bytes: a.Bytes, CreatedAt: v.CreatedAt}
		if v.Edges.Brief != nil {
			u.Title = v.Edges.Brief.Title
		}
		out = append(out, u)
	}
	return out, nil
}

// UploadedVideoFile is the stored key of a finished upload of this tenant, or not found.
func (s *Service) UploadedVideoFile(ctx context.Context, tenantID, versionID uuid.UUID) (key string, bytes int64, err error) {
	a, err := s.db.CreativeAsset.Query().
		Where(creativeasset.TenantID(tenantID), creativeasset.VersionID(versionID), creativeasset.KindEQ(AssetVideo), creativeasset.PurgedAtIsNil()).
		Order(ent.Desc(creativeasset.FieldCreatedAt)).First(ctx)
	if err != nil {
		return "", 0, err
	}
	return a.StorageKey, a.Bytes, nil
}

// ListUploads handles GET /api/v1/creative/uploads?use=scene: the finished uploads to pick from.
// @Summary List your uploaded videos (compressed and ready)
// @Tags Creative
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param use query string false "post, scene or testimonial"
// @Success 200 {object} map[string]interface{}
// @Security bearerAuth
// @Router /creative/uploads [get]
func (h *Handler) ListUploads(w http.ResponseWriter, r *http.Request) {
	tid, ok := tenantOf(w, r)
	if !ok {
		return
	}
	use := r.URL.Query().Get("use")
	if use != "" && !UploadUses[use] {
		httpapi.Error(w, http.StatusBadRequest, "invalid_request", "use must be post, scene, testimonial or remix", nil)
		return
	}
	list, err := h.svc.ListUploads(r.Context(), tid, use)
	if err != nil {
		h.fail(w, err)
		return
	}
	httpapi.JSON(w, http.StatusOK, map[string]any{"uploads": list})
}

// isUpload reports a version made from an uploaded video.
func isUpload(v *ent.CreativeVersion) bool { return str(v.Metadata["source"]) == SourceUpload }

// WithUploads gives the renderer the bucket to sign the original for marketflow-ai.
func (r *Renderer) WithUploads(store *objectstore.Store) *Renderer {
	r.uploads = store
	return r
}

// startTranscode starts the encode of a queued upload as a media job of its version.
func (r *Renderer) startTranscode(ctx context.Context, v *ent.CreativeVersion) {
	meta := copyMap(v.Metadata)
	key := str(meta["source_key"])
	fail := func(reason string) {
		_, _ = r.db.CreativeVersion.Update().Where(creativeversion.ID(v.ID), creativeversion.StatusEQ(StatusRendering)).
			SetStatus(StatusFailed).SetError(reason).Save(ctx)
	}
	if r.uploads == nil || !r.uploads.Enabled() || key == "" {
		fail("the uploaded video cannot be read here")
		return
	}
	link, err := r.uploads.DownloadURL(key, "", uploadSourceTTL)
	if err != nil {
		r.logger.Warn("upload source link not signed", zap.String("version_id", v.ID.String()), zap.Error(err))
		fail("the uploaded video cannot be read; upload it again")
		return
	}
	call := map[string]any{"tenant_id": v.TenantID.String(), "version_id": v.ID.String(), "source_url": link, "source_key": key}
	if n := intOf(meta["max_seconds"]); n > 0 {
		call["max_seconds"] = n
	}
	if enc := svcconfig.MediaEncode(ctx, r.db, v.TenantID); enc != nil {
		call["encode"] = enc
	}
	r.startJob(ctx, v, meta, "/api/v1/internal/creative/transcode", call)
}

// StartUpload handles POST /api/v1/creative/uploads: the links to send an owner's own video to.
// @Summary Start uploading your own video or premade poster (prepared for posting, free)
// @Tags Creative
// @Accept json
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param request body UploadInput true "The file's name, type, size and shown size"
// @Success 201 {object} UploadTicket
// @Failure 400 {object} httpapi.ErrorResponse
// @Security bearerAuth
// @Router /creative/uploads [post]
func (h *Handler) StartUpload(w http.ResponseWriter, r *http.Request) {
	tid, ok := tenantOf(w, r)
	if !ok {
		return
	}
	var in UploadInput
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&in); err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_body", "invalid json", nil)
		return
	}
	t, err := h.svc.StartUpload(r.Context(), tid, briefCreator(r, nil), in)
	if err != nil {
		h.fail(w, err)
		return
	}
	httpapi.JSON(w, http.StatusCreated, t)
}

// CompleteUpload handles POST /api/v1/creative/uploads/{id}/complete: the file is sent; check it
// and start its encode.
// @Summary Finish an upload and start compressing the video
// @Tags Creative
// @Accept json
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param id path string true "Version UUID"
// @Success 202 {object} map[string]interface{}
// @Failure 400 {object} httpapi.ErrorResponse
// @Security bearerAuth
// @Router /creative/uploads/{id}/complete [post]
func (h *Handler) CompleteUpload(w http.ResponseWriter, r *http.Request) {
	tid, ok := tenantOf(w, r)
	if !ok {
		return
	}
	id, ok := idParam(w, r)
	if !ok {
		return
	}
	var in struct {
		Parts []UploadPart `json:"parts"`
	}
	if r.ContentLength != 0 {
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 256<<10)).Decode(&in); err != nil {
			httpapi.Error(w, http.StatusBadRequest, "invalid_body", "invalid json", nil)
			return
		}
	}
	v, err := h.svc.CompleteUpload(r.Context(), tid, id, in.Parts)
	if err != nil {
		h.fail(w, err)
		return
	}
	httpapi.JSON(w, http.StatusAccepted, v)
}
