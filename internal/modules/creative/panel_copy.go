package creative

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"entgo.io/ent/dialect/sql"
	"entgo.io/ent/dialect/sql/sqljson"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/creativeasset"
	"github.com/bengobox/marketflow-api/internal/ent/creativebrief"
	"github.com/bengobox/marketflow-api/internal/ent/creativeversion"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
)

// A finished video in another shape (owner, 2026-12-28: an ad platform gets every video wide, square
// and tall). The whole video stays as it is on one side of the frame. The rest is a panel in the brand
// colour with the logo, the offering's picture, the headline, the call to action and the contacts
// (marketflow-ai media.ReframeWithPanel): never blurred sides, never empty bars (owner, 2026-12-04).
// It is drawn with local ffmpeg, so it costs no AI credits.

// panelSuffix marks a panel copy's format in its metadata and its job. A post looks for its copy by
// the plain format (publishing.EntReframer), so it never picks up one made for ads.
const panelSuffix = "-panel"

// maxPanelTries bounds how often a copy that fails is started again.
const maxPanelTries = 3

// minPanelShare is the least part of the frame marketflow-ai draws a panel in (media.panelLayout).
const minPanelShare = 0.25

var (
	// ErrPanelPending: the copy is being made; ask again later.
	ErrPanelPending = errors.New("the video's other shape is still being made")
	// ErrPanelRefused: the copy cannot be made, so asking again changes nothing.
	ErrPanelRefused = errors.New("the video's other shape could not be made")
)

// PanelAbout is what the video advertises, for a video whose own record does not say it (an upload).
type PanelAbout struct {
	Offer    string
	PhotoURL string
}

// PanelFits reports whether a video of this size leaves room for a panel in the format.
func PanelFits(width, height int, format string) bool {
	ws, hs, _ := strings.Cut(format, "x")
	w, err1 := strconv.Atoi(ws)
	h, err2 := strconv.Atoi(hs)
	if err1 != nil || err2 != nil || w <= 0 || h <= 0 || width <= 0 || height <= 0 {
		return false
	}
	src, dst := float64(width)/float64(height), float64(w)/float64(h)
	return 1-min(src/dst, dst/src) >= minPanelShare
}

// panelCall is marketflow-ai's POST /api/v1/internal/creative/reframe body with a panel.
type panelCall struct {
	TenantID  string         `json:"tenant_id"`
	VersionID string         `json:"version_id"`
	SourceURL string         `json:"source_url"`
	Format    string         `json:"format"`
	Encode    map[string]any `json:"encode,omitempty"`
	Panel     panelWords     `json:"panel"`
}

type panelWords struct {
	endCardWords
	PhotoURL string `json:"photo_url,omitempty"`
}

// PanelCopy returns the copy of a finished video in the format with a panel beside it. The first call
// starts the work and answers ErrPanelPending; a later call stores the copy next to the video.
func (r *Renderer) PanelCopy(ctx context.Context, src *ent.CreativeAsset, format string, about PanelAbout) (*ent.CreativeAsset, error) {
	if !PanelFits(src.Width, src.Height, format) {
		return nil, fmt.Errorf("%w: it already has this shape", ErrPanelRefused)
	}
	name := format + panelSuffix
	got, err := r.db.CreativeAsset.Query().
		Where(creativeasset.TenantID(src.TenantID), creativeasset.VersionID(src.VersionID),
			creativeasset.KindEQ(AssetRendition), creativeasset.PurgedAtIsNil(),
			func(s *sql.Selector) {
				s.Where(sql.And(
					sqljson.ValueEQ(creativeasset.FieldMetadata, src.ID.String(), sqljson.Path("source_asset_id")),
					sqljson.ValueEQ(creativeasset.FieldMetadata, name, sqljson.Path("format")),
				))
			}).
		Order(ent.Desc(creativeasset.FieldCreatedAt)).First(ctx)
	if !ent.IsNotFound(err) {
		return got, err
	}
	job, err := r.jobRequest(ctx, http.MethodGet, "/api/v1/internal/creative/jobs/"+url.PathEscape(src.VersionID.String()+":reframe:"+name), nil)
	if errors.Is(err, errJobLost) || (err == nil && job.Status == "failed" && job.Attempt < maxPanelTries) {
		// None yet, or a failed one to start again.
		var call panelCall
		if call, err = r.panelCall(ctx, src, format, about); err != nil {
			return nil, err
		}
		job, err = r.jobRequest(ctx, http.MethodPost, "/api/v1/internal/creative/reframe", call)
	}
	var refused *aiError
	switch {
	case errors.Is(err, errJobBusy):
		return nil, ErrPanelPending
	case errors.As(err, &refused):
		return nil, fmt.Errorf("%w: %s", ErrPanelRefused, refused.msg)
	case err != nil:
		return nil, err
	case job.Status == "failed" && job.Attempt >= maxPanelTries:
		return nil, fmt.Errorf("%w: %s", ErrPanelRefused, job.Error)
	case job.Status != "done":
		return nil, ErrPanelPending
	case job.Result == nil || job.Result.URL == "" || job.Result.Key == "" || job.Result.Width <= 0:
		return nil, errors.New("marketflow-ai sent an unreadable video copy")
	}
	res := job.Result
	return r.db.CreativeAsset.Create().
		SetTenantID(src.TenantID).SetVersionID(src.VersionID).SetKind(AssetRendition).
		SetStorageKey(res.Key).SetURL(res.URL).SetBytes(res.Bytes).
		SetWidth(res.Width).SetHeight(res.Height).SetDurationMs(src.DurationMs).SetSha256(res.SHA256).
		SetMetadata(map[string]any{"source_asset_id": src.ID.String(), "format": name}).
		Save(ctx)
}

// panelCall reads what the panel shows: the ad's own end card first, then its headline, then the
// offering's name. An uploaded video has none of these on record, so it takes what the caller knows
// and, last, the business's name. Nothing is made up.
func (r *Renderer) panelCall(ctx context.Context, src *ent.CreativeAsset, format string, about PanelAbout) (panelCall, error) {
	v, err := r.db.CreativeVersion.Query().Where(creativeversion.ID(src.VersionID), creativeversion.TenantID(src.TenantID)).Only(ctx)
	if err != nil {
		return panelCall{}, err
	}
	b, err := r.db.CreativeBrief.Query().Where(creativebrief.ID(v.BriefID)).Only(ctx)
	if err != nil {
		return panelCall{}, err
	}
	place := r.resolvePlace(ctx, v.TenantID, b.Offering, false)
	w := r.endCardWordsFor(ctx, v, b, place)
	offer := firstNonEmpty(about.Offer, str(b.Offering["name"]))
	if w.Headline == "" {
		w.Headline, w.Subline = firstNonEmpty(str(v.Copy["headline"]), offer, place.Brand), firstNonEmpty(w.Subline, str(v.Copy["subline"]))
	}
	if w.Subline == "" && w.Headline != place.Brand {
		w.Subline = place.Brand
	}
	if w.CTA == "" {
		w.CTA = str(v.Copy["cta"])
	}
	if w.Accent == "" {
		// An upload's brief carries no brand colours: the profile's own.
		brand := tenantBrand(ctx, r.db, v.TenantID)
		w.Accent = str(brand["accent"])
		if len(w.LogoPlate.Tints) == 0 {
			w.LogoPlate.Tints = brandColours(w.Accent, nil)
		}
	}
	w.Accent = longHex(w.Accent)
	photo := about.PhotoURL
	if photos := strs(v.Metadata["photo_urls"]); photo == "" && len(photos) > 0 {
		photo = photos[0]
	}
	return panelCall{TenantID: v.TenantID.String(), VersionID: v.ID.String(), SourceURL: src.URL, Format: format,
		Encode: svcconfig.MediaEncode(ctx, r.db, v.TenantID), Panel: panelWords{endCardWords: w, PhotoURL: photo}}, nil
}

// longHex writes a #rgb colour as #rrggbb, the only form marketflow-ai reads; anything else that is no
// colour becomes "" (its own default).
func longHex(c string) string {
	if !hexColor.MatchString(c) {
		return ""
	}
	if len(c) == 4 {
		return "#" + strings.Repeat(c[1:2], 2) + strings.Repeat(c[2:3], 2) + strings.Repeat(c[3:4], 2)
	}
	return c
}
