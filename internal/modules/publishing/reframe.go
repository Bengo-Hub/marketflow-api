package publishing

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"entgo.io/ent/dialect/sql"
	"entgo.io/ent/dialect/sql/sqljson"
	"github.com/Bengo-Hub/httpware"
	"github.com/google/uuid"
	"golang.org/x/sync/singleflight"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/creativeasset"
)

// VerticalFormat is the 9:16 shape YouTube Shorts, Facebook and Instagram Reels and TikTok play.
const VerticalFormat = "1080x1920"

// KindRendition is a CreativeAsset holding a finished ad reshaped for a platform; its metadata
// names the source asset (source_asset_id) and the shape (format).
const KindRendition = "rendition"

// wantsVertical: every organic platform MarketFlow posts to shows short videos full screen, 9:16.
func wantsVertical(platform string) bool {
	switch platform {
	case Facebook, Instagram, YouTube, TikTok:
		return true
	}
	return false
}

// needsReframe reports whether the video must be reshaped before it goes to the platform.
func needsReframe(platform string, v Video) bool {
	return wantsVertical(platform) && v.Width > 0 && v.Height > 0 && v.Width >= v.Height
}

// AsPosted is the video as the platform will get it: a landscape or square ad goes to a vertical
// platform as its 9:16 copy when the copy can be made. Preflight checks this, not the source.
func AsPosted(platform string, v Video, canReframe bool) Video {
	if canReframe && needsReframe(platform, v) {
		v.Width, v.Height = 1080, 1920
	}
	return v
}

// Reframer gives the 9:16 copy of a video asset, making and storing it the first time.
type Reframer interface {
	Vertical(ctx context.Context, tenantID, assetID string) (Video, string, error)
}

// EntReframer keeps each copy as a rendition asset of the same version and asks marketflow-ai to
// make a missing one (POST /api/v1/internal/creative/reframe, local ffmpeg, free). Posts of the
// same video to several platforms at once share one encode.
type EntReframer struct {
	DB         *ent.Client
	AIURL      string
	ServiceKey string
	HTTP       *http.Client
	group      singleflight.Group
}

// reframeTimeout bounds one encode: a 90 s ad takes well under this on a pod's CPU.
const reframeTimeout = 5 * time.Minute

// Vertical returns the asset's 9:16 copy and the copy's asset id.
func (r *EntReframer) Vertical(ctx context.Context, tenantID, assetID string) (Video, string, error) {
	tid, err := uuid.Parse(tenantID)
	if err != nil {
		return Video{}, "", fmt.Errorf("reframe: tenant id: %w", err)
	}
	aid, err := uuid.Parse(assetID)
	if err != nil {
		return Video{}, "", fmt.Errorf("reframe: asset id: %w", err)
	}
	out, err, _ := r.group.Do(assetID+":"+VerticalFormat, func() (any, error) {
		return r.vertical(ctx, tid, aid)
	})
	if err != nil {
		return Video{}, "", err
	}
	row := out.(*ent.CreativeAsset)
	return videoOf(row), row.ID.String(), nil
}

func (r *EntReframer) vertical(ctx context.Context, tid, aid uuid.UUID) (*ent.CreativeAsset, error) {
	src, err := r.DB.CreativeAsset.Query().
		Where(creativeasset.IDEQ(aid), creativeasset.TenantIDEQ(tid), creativeasset.PurgedAtIsNil()).
		Only(ctx)
	if err != nil {
		return nil, fmt.Errorf("the video for this post no longer exists")
	}
	if got, err := r.existing(ctx, src); err == nil {
		return got, nil
	} else if !ent.IsNotFound(err) {
		return nil, err
	}
	res, err := r.make(ctx, src)
	if err != nil {
		return nil, err
	}
	md := map[string]any{"source_asset_id": src.ID.String(), "format": VerticalFormat}
	if fps, ok := src.Metadata["fps"]; ok {
		md["fps"] = fps
	}
	return r.DB.CreativeAsset.Create().
		SetTenantID(tid).SetVersionID(src.VersionID).SetKind(KindRendition).
		SetStorageKey(res.Key).SetURL(res.URL).SetBytes(res.Bytes).
		SetWidth(res.Width).SetHeight(res.Height).SetDurationMs(src.DurationMs).
		SetSha256(res.SHA256).SetMetadata(md).
		Save(ctx)
}

// existing finds a live copy of src in the vertical format.
func (r *EntReframer) existing(ctx context.Context, src *ent.CreativeAsset) (*ent.CreativeAsset, error) {
	return r.DB.CreativeAsset.Query().
		Where(
			creativeasset.TenantIDEQ(src.TenantID),
			creativeasset.VersionIDEQ(src.VersionID),
			creativeasset.KindEQ(KindRendition),
			creativeasset.PurgedAtIsNil(),
			func(s *sql.Selector) {
				s.Where(sql.And(
					sqljson.ValueEQ(creativeasset.FieldMetadata, src.ID.String(), sqljson.Path("source_asset_id")),
					sqljson.ValueEQ(creativeasset.FieldMetadata, VerticalFormat, sqljson.Path("format")),
				))
			},
		).
		Order(ent.Desc(creativeasset.FieldCreatedAt)).
		First(ctx)
}

type reframeResult struct {
	URL    string `json:"url"`
	Key    string `json:"key"`
	Bytes  int64  `json:"bytes"`
	Width  int    `json:"width"`
	Height int    `json:"height"`
	SHA256 string `json:"sha256"`
}

func (r *EntReframer) make(ctx context.Context, src *ent.CreativeAsset) (*reframeResult, error) {
	if r.AIURL == "" {
		return nil, fmt.Errorf("reframing is not configured (marketflow-ai URL missing)")
	}
	body, _ := json.Marshal(map[string]string{
		"tenant_id": src.TenantID.String(), "version_id": src.VersionID.String(),
		"source_url": src.URL, "format": VerticalFormat,
	})
	ctx, cancel := context.WithTimeout(ctx, reframeTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		strings.TrimRight(r.AIURL, "/")+"/api/v1/internal/creative/reframe", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(httpware.HeaderAPIKey, r.ServiceKey)
	hc := r.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: reframeTimeout}
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("making the 9:16 version: %w", err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode != http.StatusOK {
		var e struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(data, &e)
		if e.Error == "" {
			e.Error = http.StatusText(resp.StatusCode)
		}
		return nil, fmt.Errorf("making the 9:16 version: %s", e.Error)
	}
	var res reframeResult
	if err := json.Unmarshal(data, &res); err != nil || res.URL == "" || res.Key == "" || res.Width == 0 {
		return nil, fmt.Errorf("making the 9:16 version: unreadable reply")
	}
	return &res, nil
}

func videoOf(a *ent.CreativeAsset) Video {
	fps, _ := a.Metadata["fps"].(float64)
	return Video{URL: a.URL, Bytes: a.Bytes, DurationMS: a.DurationMs, Width: a.Width, Height: a.Height, FPS: fps}
}
