package creative

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"

	"entgo.io/ent/dialect/sql"
	"entgo.io/ent/dialect/sql/sqljson"
	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/creativeasset"
	"github.com/bengobox/marketflow-api/internal/ent/creativeversion"
	"github.com/bengobox/marketflow-api/internal/platform/library"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
)

// Short clips from a phone or laptop (owner, 2026-12-03): a clip uploaded for an ad scene or as a
// remix reference is short (max_seconds, default 60; owner 2026-12-07) and small (max_mb, default 200), an MP4, MOV
// or WebM. It goes through the same direct upload and transcode job as any uploaded video
// (upload.go; the transcode refuses a longer clip too), counts toward the plan's space and daily
// uploads (library.Guard) and shows in the Studio's picker as a clip tile (AssetCandidate kind
// "clip"). Once used in a finished ad it may be recycled (input_recycle.go).

// ClipUploadsKey is the svcconfig object, platform row with a tenant's fields over it:
// {"max_seconds": 60, "max_mb": 200}.
const ClipUploadsKey = "creative.clip_uploads"

// AssetFromUpload marks a clip the owner uploaded from a device in the picker.
const AssetFromUpload = "upload"

// ClipRules are the limits of a short clip upload.
type ClipRules struct {
	MaxSeconds int `json:"max_seconds"`
	MaxMB      int `json:"max_mb"`
}

var defaultClipRules = ClipRules{MaxSeconds: 60, MaxMB: 200}

func clipRulesFrom(obj map[string]any) ClipRules {
	r := defaultClipRules
	r.MaxSeconds = intIn(obj["max_seconds"], 3, 180, r.MaxSeconds)
	r.MaxMB = intIn(obj["max_mb"], 5, 1024, r.MaxMB)
	return r
}

// clipRules reads the tenant's clip limits.
func (s *Service) clipRules(ctx context.Context, tenantID uuid.UUID) ClipRules {
	return clipRulesFrom(svcconfig.Object(ctx, s.db, tenantID, ClipUploadsKey))
}

// isClipUse reports an upload use that makes a short clip.
func isClipUse(use string) bool {
	for _, u := range library.ClipUses {
		if u == use {
			return true
		}
	}
	return false
}

// clipTypes are the clip formats phones and laptops record.
var clipTypes = map[string]string{"video/mp4": ".mp4", "video/quicktime": ".mov", "video/webm": ".webm"}

// checkClip refuses a clip over the limits or of another type, then makes room (recycling used
// uploads) and checks the plan's space and daily uploads.
func (s *Service) checkClip(ctx context.Context, tenantID uuid.UUID, in *UploadInput) (ClipRules, error) {
	rules := s.clipRules(ctx, tenantID)
	ct := strings.ToLower(strings.TrimSpace(strings.SplitN(in.ContentType, ";", 2)[0]))
	ext := strings.ToLower(filepath.Ext(in.Filename))
	if _, ok := clipTypes[ct]; !ok && ext != ".mp4" && ext != ".mov" && ext != ".webm" {
		return rules, fmt.Errorf("%w: a clip is an MP4, MOV or WebM video", ErrInvalid)
	}
	if in.Size > int64(rules.MaxMB)<<20 {
		return rules, fmt.Errorf("%w: a clip is up to %d MB; trim it or record a shorter one", ErrInvalid, rules.MaxMB)
	}
	if in.DurationMs <= 0 {
		return rules, fmt.Errorf("%w: the clip's length could not be read; try another file", ErrInvalid)
	}
	if in.DurationMs > rules.MaxSeconds*1000+500 {
		return rules, fmt.Errorf("%w: a clip is up to %d seconds; this one is %d", ErrInvalid, rules.MaxSeconds, (in.DurationMs+500)/1000)
	}
	// Used uploads over the recycle level make room first, then the plan's limits apply.
	s.inputs.Recycle(ctx, tenantID)
	if s.library != nil {
		if err := s.library.Check(ctx, tenantID, 1, in.Size, true); err != nil {
			return rules, err
		}
		if err := s.library.Reserve(ctx, 1); err != nil {
			return rules, err
		}
	}
	return rules, nil
}

// DeviceClipCandidates are the tenant's uploaded videos as picker tiles (kind "clip"), newest
// first; they go to a video ad's footage_urls when ticked. Every upload is offered, ready or
// approved and whatever it was uploaded for (owner, 2026-12-05: an approved 10 s ad uploaded to
// post could not be remixed into another video); only scene clips were offered before.
func (s *Service) DeviceClipCandidates(ctx context.Context, tenantID uuid.UUID) []AssetCandidate {
	vs, err := s.db.CreativeVersion.Query().
		Where(creativeversion.TenantID(tenantID), creativeversion.KindEQ(KindVideo), creativeversion.StatusIn(StatusReady, StatusApproved),
			func(sel *sql.Selector) {
				sel.Where(sqljson.ValueEQ(creativeversion.FieldMetadata, SourceUpload, sqljson.Path("source")))
			}).
		WithBrief().
		WithAssets(func(aq *ent.CreativeAssetQuery) {
			aq.Where(creativeasset.KindEQ(AssetVideo), creativeasset.PurgedAtIsNil())
		}).
		Order(ent.Desc(creativeversion.FieldCreatedAt)).
		Limit(uploadsListMax).All(ctx)
	if err != nil {
		return nil
	}
	var out []AssetCandidate
	for _, v := range vs {
		if len(v.Edges.Assets) == 0 {
			continue
		}
		a := v.Edges.Assets[0]
		from := "Your clip"
		if v.Edges.Brief != nil && strings.TrimSpace(v.Edges.Brief.Title) != "" {
			from += ": " + v.Edges.Brief.Title
		}
		out = append(out, AssetCandidate{URL: a.URL, Source: AssetFromUpload, From: from, Kind: "clip",
			DurationS: float64(a.DurationMs) / 1000, Fits: true})
	}
	return out
}

// metaOwnerScenes is a video ad's choice to make real scenes from the owner's photos and clips
// (marketflow-ai media/owner_media.go). Ads made before it have no key and are made as before.
const metaOwnerScenes = "owner_scenes"

// ownerScenes reports a video ad made with scenes from the owner's media: template ads only
// (a presenter ad already animates its product and b-roll scenes).
func ownerScenes(v *ent.CreativeVersion) bool {
	return v.Metadata[metaOwnerScenes] == true && !isPresenter(videoKind(v))
}
