// Package creative owns the Creative Studio data in marketflow-api (Sprint 15):
// briefs, the poster and video versions made from them, and their stored files.
// marketflow-ai makes the media (POST /api/v1/internal/creative/poster); the
// worker's Renderer calls it for queued versions and the Purger deletes draft
// files once they expire.
package creative

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/Bengo-Hub/httpware/objectstore"
	ratelimit "github.com/Bengo-Hub/shared-ratelimit"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/creativeasset"
	"github.com/bengobox/marketflow-api/internal/ent/creativebrief"
	"github.com/bengobox/marketflow-api/internal/ent/creativeversion"
	"github.com/bengobox/marketflow-api/internal/modules/brandimages"
	"github.com/bengobox/marketflow-api/internal/modules/marketingos"
	"github.com/bengobox/marketflow-api/internal/platform/compliance"
	"github.com/bengobox/marketflow-api/internal/platform/library"
	"github.com/bengobox/marketflow-api/internal/platform/shareddefaults"
	"github.com/google/uuid"
	"go.uber.org/zap"
)

// Version statuses.
const (
	StatusQueued     = "queued"
	StatusRendering  = "rendering"
	StatusReady      = "ready"
	StatusFailed     = "failed"
	StatusApproved   = "approved"
	StatusRejected   = "rejected"
	StatusSuperseded = "superseded"
	// StatusScriptReady is a video ad whose script waits for the owner's review
	// (and edits) before any render is paid for.
	StatusScriptReady = "script_ready"
)

// Limits.
const (
	// maxLiveDrafts caps a tenant's versions that are queued, rendering or
	// waiting for review (the free-tier guard in the sprint plan).
	maxLiveDrafts = 5
	// DraftTTL is how long an unapproved draft's files are kept.
	DraftTTL = 72 * time.Hour
	// supersededTTL keeps the other drafts of a brief for a day after one of
	// them is approved.
	supersededTTL = 24 * time.Hour
	// extendedTTL is a draft's lifetime after its one extension.
	extendedTTL  = 7 * 24 * time.Hour
	maxPromptLen = 2000
	maxCopyLen   = 200
	maxPhotos    = 4
)

var (
	objectives = map[string]bool{"sales": true, "leads": true, "awareness": true, "traffic": true}
	languages  = map[string]bool{"en": true, "sw": true, "mix": true}
	formats    = map[string]bool{"1920x1080": true, "1080x1080": true, "1080x1350": true, "1080x1920": true}
	tiers      = map[string]bool{"standard": true, "premium": true}
)

// ErrInvalid marks a request the caller must fix (400).
var ErrInvalid = errors.New("invalid")

// ErrConflict marks a change the version's status does not allow (409).
var ErrConflict = errors.New("conflict")

// ErrDraftLimit is returned when the tenant has too many live drafts (429).
var ErrDraftLimit = errors.New("too many drafts waiting")

// ErrDailyCap is returned when the tenant has used today's paid renders (429).
var ErrDailyCap = errors.New("daily render limit reached")

func invalid(msg string) error { return fmt.Errorf("%w: %s", ErrInvalid, msg) }

// Version kinds.
const (
	KindPoster = "poster"
	// KindVideo is a motion poster: a short clip made from a finished poster's scene.
	KindVideo = "video"
	// KindVideoAd is a template video ad: a script, then the owner's photos and
	// footage with a voice-over, captions and an end card (video_ad.go).
	KindVideoAd = "video_ad"
)

// Asset kinds.
const (
	AssetImage = "image"
	// AssetScene is the poster's scene without text, kept for free text edits.
	AssetScene = "scene"
	// AssetVideo is a motion poster's clip.
	AssetVideo = "video"
	// AssetKeyframe is a storyboard still or a presenter ad's actor.
	AssetKeyframe = "keyframe"
	// AssetAudio is a scene's voice-over; AssetSceneClip a scene's generated clip.
	AssetAudio     = "audio"
	AssetSceneClip = "scene_clip"
	// AssetRendition is a finished picture or video in another shape (publishing.KindRendition,
	// panel_copy.go); its metadata names the source asset and the shape.
	AssetRendition = "rendition"
)

// Service is the Creative Studio data layer.
type Service struct {
	// library keeps approvals within the plan's kept files; nil checks nothing (WithLibrary).
	library *library.Guard
	// gate reads an ad's words before it is approved (compliance_gate.go); nil checks nothing.
	gate *compliance.Gate
	// pickAssets is the picker's own pictures and clip for a brief (AssetFinder.Preselected), used by a
	// video ad made without the picker; nil keeps the old defaults (WithAssetPicker).
	pickAssets func(ctx context.Context, tenantID, briefID uuid.UUID) (photos, clips []string)
	// footageDescribers say what an ad's clips show (footage_info.go); none leaves the writer
	// knowing clips by number only (WithFootageDescriber).
	footageDescribers []FootageDescriber
	// inputs recycles device uploads used as generation inputs (input_recycle.go); nil keeps them.
	inputs *InputRecycler
	// crossShare reports a plan that shares Google-made pictures with the Studio's ads and posts
	// for Meta and TikTok (adtier.CrossShare); nil shares none (WithCrossShare).
	crossShare func(ctx context.Context, tenantID uuid.UUID) bool
	db         *ent.Client
	quota      *ratelimit.Quota // daily paid-render cap; nil turns it off
	// leadFunnels publishes each new ad's lead page; nil leaves ads without one (tests).
	leadFunnels LeadFunnelMaker
	logger      *zap.Logger
	nowFn       func() time.Time
	// files deletes stored files at once (a version deleted permanently); nil refuses that.
	files FileDeleter
	// uploads is the bucket for an owner's own videos (upload.go); nil turns uploads off.
	uploads *objectstore.Store
	// brandImagesMin is how many brand images a video ad needs (brand_gate.go); 0 uses the default.
	brandImagesMin int
	// hasFeature is the video plan gate's entitlement check (plan_gate.go); nil turns it off.
	hasFeature func(ctx context.Context, tenantID, feature string) bool
	// creditBalance refuses paid work at 0 AI credits before it is queued (credits_gate.go); nil turns it off.
	creditBalance CreditBalanceFunc
	// studio is the plan gate of the Studio tools (remix, tactics, teaser series; studio_gate.go);
	// nil turns it off.
	studio *StudioGate
	// keeper keeps copies of ticked social and stock pictures when an ad uses them (asset_keep.go);
	// nil leaves their links.
	keeper LinkedPictureStore
}

// NewService builds the service.
func NewService(db *ent.Client, logger *zap.Logger) *Service {
	s := &Service{db: db, logger: logger.Named("creative"), nowFn: time.Now}
	// Clips from a brand resource pool are always described to the script writer.
	if db != nil {
		s.footageDescribers = []FootageDescriber{poolFootage(db)}
	}
	return s
}

// WithQuota turns on the per-tenant daily cap on paid renders (shared ratelimit,
// Redis day buckets; it fails open when Redis is down).
func (s *Service) WithQuota(q *ratelimit.Quota) *Service {
	s.quota = q
	return s
}

// BriefInput creates or changes a brief. Nil fields are left as they are.
type BriefInput struct {
	Title     *string        `json:"title"`
	Offering  map[string]any `json:"offering"`
	Objective *string        `json:"objective"`
	Audience  *string        `json:"audience"`
	// Audiences are the Studio's "Who is it for?" picks (owner, 2026-11-30: several at once). They
	// are kept in metadata.audiences and joined with "; " into Audience, which every prompt reads.
	Audiences []string       `json:"audiences"`
	Language  *string        `json:"language"`
	Status    *string        `json:"status"`
	Metadata  map[string]any `json:"metadata"`

	// mergeMetadata makes UpdateBrief merge Metadata into the brief's own instead of replacing it
	// (a person's update, brief_meta.go). Never set from a request body.
	mergeMetadata bool
}

func (in *BriefInput) validate(create bool) error {
	if in.Title != nil {
		t := strings.TrimSpace(*in.Title)
		if t == "" || len(t) > 160 {
			return invalid("title is required (max 160 characters)")
		}
		in.Title = &t
	} else if create {
		return invalid("title is required")
	}
	if in.Objective != nil && !objectives[*in.Objective] {
		return invalid("objective must be sales, leads, awareness or traffic")
	}
	if in.Language != nil && !languages[*in.Language] {
		return invalid("language must be en, sw or mix")
	}
	if err := in.joinAudiences(); err != nil {
		return err
	}
	if in.Audience != nil && len(*in.Audience) > 500 {
		return invalid("audience is limited to 500 characters")
	}
	if in.Status != nil && *in.Status != "active" && *in.Status != "archived" {
		return invalid("status must be active or archived")
	}
	return validateBriefPlan(in.Metadata)
}

// Audience limits: at most maxAudiences picks of maxAudienceLen characters each.
const (
	maxAudiences   = 5
	maxAudienceLen = 200
)

// joinAudiences cleans the audiences list (trimmed, no repeats, at most five) and, when given,
// makes it the brief's audience text and metadata.audiences. An empty list clears both.
func (in *BriefInput) joinAudiences() error {
	if in.Audiences == nil {
		return nil
	}
	var list []any
	var text []string
	seen := map[string]bool{}
	for _, a := range in.Audiences {
		a = strings.Join(strings.Fields(strings.ReplaceAll(a, ";", ",")), " ")
		if a == "" || seen[strings.ToLower(a)] {
			continue
		}
		if len([]rune(a)) > maxAudienceLen {
			return invalid(fmt.Sprintf("each audience is limited to %d characters", maxAudienceLen))
		}
		seen[strings.ToLower(a)] = true
		list, text = append(list, a), append(text, a)
	}
	if len(text) > maxAudiences {
		return invalid(fmt.Sprintf("pick at most %d audiences", maxAudiences))
	}
	joined := strings.Join(text, "; ")
	in.Audience = &joined
	if in.Metadata == nil {
		// Only the audiences change: an update merges them in rather than replacing metadata.
		in.Metadata, in.mergeMetadata = map[string]any{}, true
	}
	if list == nil {
		list = []any{}
	}
	in.Metadata["audiences"] = list
	return nil
}

// CreateBrief adds a brief.
func (s *Service) CreateBrief(ctx context.Context, tenantID uuid.UUID, createdBy *uuid.UUID, in BriefInput) (*ent.CreativeBrief, error) {
	if err := in.validate(true); err != nil {
		return nil, err
	}
	// A brief without a language of its own takes the business's default ad language (brand
	// context ad_language); none leaves the schema's default.
	if in.Language == nil {
		if t, err := s.db.Tenant.Get(ctx, tenantID); err == nil {
			if l := marketingos.AdLanguageFor(t); l != "" {
				in.Language = &l
			}
		}
	}
	c := s.db.CreativeBrief.Create().
		SetTenantID(tenantID).
		SetTitle(*in.Title).
		SetNillableObjective(in.Objective).
		SetNillableAudience(in.Audience).
		SetNillableLanguage(in.Language).
		SetNillableCreatedBy(createdBy)
	if in.Offering != nil {
		c.SetOffering(in.Offering)
	}
	meta := copyMap(in.Metadata)
	if _, ok := meta["brand"]; !ok {
		if brand := tenantBrand(ctx, s.db, tenantID); brand != nil {
			meta["brand"] = brand
		}
	}
	if len(meta) > 0 {
		c.SetMetadata(meta)
	}
	b, err := c.Save(ctx)
	if err != nil {
		return nil, err
	}
	return s.attachLeadFunnel(ctx, b), nil
}

// tenantBrand is the brief's brand block (accent, logo_url, palette) from the tenant's profile:
// brand_primary_color and logo_url, the keys the profile page saves. The poster, motion and video
// ad renders read it from the brief. Nil when the profile has neither.
func tenantBrand(ctx context.Context, db *ent.Client, tenantID uuid.UUID) map[string]any {
	t, err := db.Tenant.Get(ctx, tenantID)
	if err != nil {
		return nil
	}
	brand := map[string]any{}
	if c := shareddefaults.Str(t, "brand_primary_color"); hexColor.MatchString(c) {
		brand["accent"] = c
		brand["palette"] = []any{c}
	}
	if l := brandLogo(ctx, db, tenantID, nil); l != "" {
		brand["logo_url"] = l
	}
	if len(brand) == 0 {
		return nil
	}
	return brand
}

// hexColor is a #rgb or #rrggbb colour, the form the renders accept.
var hexColor = regexp.MustCompile(`^#(?:[0-9a-fA-F]{3}|[0-9a-fA-F]{6})$`)

// UpdateBrief changes the given fields of a brief.
func (s *Service) UpdateBrief(ctx context.Context, tenantID, id uuid.UUID, in BriefInput) (*ent.CreativeBrief, error) {
	if err := in.validate(false); err != nil {
		return nil, err
	}
	b, err := s.brief(ctx, tenantID, id)
	if err != nil {
		return nil, err
	}
	u := b.Update()
	if in.Title != nil {
		u.SetTitle(*in.Title)
	}
	if in.Offering != nil {
		u.SetOffering(in.Offering)
	}
	if in.Objective != nil {
		u.SetObjective(*in.Objective)
	}
	if in.Audience != nil {
		u.SetAudience(*in.Audience)
	}
	if in.Language != nil {
		u.SetLanguage(*in.Language)
	}
	if in.Status != nil {
		u.SetStatus(*in.Status)
	}
	if in.Metadata != nil {
		meta := in.Metadata
		if in.mergeMetadata {
			meta = copyMap(b.Metadata)
			for k, v := range in.Metadata {
				meta[k] = v
			}
		}
		u.SetMetadata(meta)
	}
	return u.Save(ctx)
}

// ListBriefs pages a tenant's briefs, newest first. An empty status means active.
func (s *Service) ListBriefs(ctx context.Context, tenantID uuid.UUID, status string, limit, offset int) ([]*ent.CreativeBrief, int, error) {
	if status == "" {
		status = "active"
	}
	q := s.db.CreativeBrief.Query().Where(creativebrief.TenantID(tenantID), creativebrief.Status(status))
	total, err := q.Clone().Count(ctx)
	if err != nil {
		return nil, 0, err
	}
	rows, err := q.Order(ent.Desc(creativebrief.FieldCreatedAt)).Limit(limit).Offset(offset).All(ctx)
	return rows, total, err
}

// GetBrief returns a brief with its latest versions and their live files.
func (s *Service) GetBrief(ctx context.Context, tenantID, id uuid.UUID) (*ent.CreativeBrief, error) {
	return s.db.CreativeBrief.Query().
		Where(creativebrief.ID(id), creativebrief.TenantID(tenantID)).
		WithVersions(func(q *ent.CreativeVersionQuery) {
			q.Order(ent.Desc(creativeversion.FieldVersionNo)).Limit(50).
				WithAssets(func(a *ent.CreativeAssetQuery) { a.Where(creativeasset.PurgedAtIsNil()) })
		}).
		Only(ctx)
}

func (s *Service) brief(ctx context.Context, tenantID, id uuid.UUID) (*ent.CreativeBrief, error) {
	return s.db.CreativeBrief.Query().Where(creativebrief.ID(id), creativebrief.TenantID(tenantID)).Only(ctx)
}

// VersionInput asks for a new poster version of a brief.
type VersionInput struct {
	Prompt          string     `json:"prompt"`
	Format          string     `json:"format"`
	Tier            string     `json:"tier"`
	Headline        string     `json:"headline"`
	Subline         string     `json:"subline"`
	Price           string     `json:"price"`
	CTA             string     `json:"cta"`
	PhotoURLs       []string   `json:"photo_urls"`
	ParentVersionID *uuid.UUID `json:"parent_version_id"`
	// Layout, Points and AccentWord come from the marketing team's poster brief (poster_layout.go):
	// how the compositor lays the words out, the list, benefit or event rows, and the one headline
	// word drawn in the brand colour.
	Layout     string   `json:"layout,omitempty"`
	Points     []string `json:"points,omitempty"`
	AccentWord string   `json:"accent_word,omitempty"`
}

func (in *VersionInput) validate() error {
	in.Prompt = strings.TrimSpace(in.Prompt)
	if in.Prompt == "" || len(in.Prompt) > maxPromptLen {
		return invalid(fmt.Sprintf("prompt is required (max %d characters)", maxPromptLen))
	}
	if in.Format == "" {
		in.Format = "1080x1350"
	}
	if !formats[in.Format] {
		return invalid("format must be 1920x1080, 1080x1080, 1080x1350 or 1080x1920")
	}
	if in.Tier == "" {
		in.Tier = "standard"
	}
	if !tiers[in.Tier] {
		return invalid("tier must be standard or premium")
	}
	for _, f := range []*string{&in.Headline, &in.Subline, &in.Price, &in.CTA} {
		*f = strings.TrimSpace(*f)
		if len(*f) > maxCopyLen {
			return invalid(fmt.Sprintf("poster text is limited to %d characters per line", maxCopyLen))
		}
	}
	if len(in.PhotoURLs) > maxPhotos {
		return invalid(fmt.Sprintf("at most %d photos", maxPhotos))
	}
	for _, u := range in.PhotoURLs {
		if !strings.HasPrefix(u, "https://") && !strings.HasPrefix(u, "http://") {
			return invalid("photo_urls must be http(s) links")
		}
	}
	in.Layout, in.Points, in.AccentWord = cleanPosterLayout(in.Layout, in.Points, in.AccentWord)
	return nil
}

// CreateVersion queues a poster version; the worker's Renderer makes it.
func (s *Service) CreateVersion(ctx context.Context, tenantID, briefID uuid.UUID, in VersionInput) (*ent.CreativeVersion, error) {
	return s.createPoster(ctx, tenantID, briefID, in, nil)
}

// createPoster is CreateVersion with metadata carried over from an earlier version (Redraw): the
// ticked brand pictures, tactics and remix. carry never overrides what the input itself sets.
func (s *Service) createPoster(ctx context.Context, tenantID, briefID uuid.UUID, in VersionInput, carry map[string]any) (*ent.CreativeVersion, error) {
	if err := in.validate(); err != nil {
		return nil, err
	}
	brief, err := s.brief(ctx, tenantID, briefID)
	if err != nil {
		return nil, err
	}
	// A poster is paid AI work the plan must include (ai_static_ads; exempt accounts and a
	// subscriptions-api outage pass, as for videos).
	if err := s.CheckVideoFeature(ctx, tenantID, FeatureStaticAds); err != nil {
		return nil, err
	}
	if in.ParentVersionID != nil {
		ok, err := s.db.CreativeVersion.Query().
			Where(creativeversion.ID(*in.ParentVersionID), creativeversion.BriefID(briefID), creativeversion.TenantID(tenantID)).
			Exist(ctx)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, invalid("parent_version_id is not a version of this brief")
		}
	}
	// A redraw replaces its old poster (deleted once this one is queued), so the old one is not
	// counted: an owner at the limit can still redraw.
	if err := s.checkLiveDrafts(ctx, tenantID, replacedVersion(carry)...); err != nil {
		return nil, err
	}
	// Last check before the insert: it consumes one of today's paid renders.
	if err := s.checkDailyCap(ctx, tenantID); err != nil {
		return nil, err
	}
	in.Subline = s.ppbPosterLine(ctx, tenantID, briefID, in.Subline)
	copyFields := map[string]any{"prompt": in.Prompt, "headline": in.Headline, "subline": in.Subline, "price": in.Price, "cta": in.CTA}
	setPosterLayout(copyFields, in.Layout, in.Points, in.AccentWord)
	meta := map[string]any{}
	for k, v := range carry {
		meta[k] = v
	}
	// Brand pictures ticked in the picker arrive as short-lived links and are kept by key; the
	// render signs them again (render.go).
	if t, err := s.db.Tenant.Get(ctx, tenantID); err == nil {
		own := map[string]bool{}
		for _, k := range brandimages.KeysWithGoogle(t.Metadata, tenantID, 0) {
			own[k] = true
		}
		if rest, chosen := splitBrandLinks(in.PhotoURLs, tenantID, own); len(chosen) > 0 {
			in.PhotoURLs = rest
			meta[metaBrandImageKeys] = chosen
		}
	}
	// Ticked Facebook, Instagram and stock pictures are kept as copies, used like ticked brand
	// pictures (asset_keep.go).
	if rest, kept := s.keepLinkedPictures(ctx, tenantID, brief, in.PhotoURLs); len(kept) > 0 {
		in.PhotoURLs = rest
		meta[metaBrandImageKeys] = appendNew(strs(meta[metaBrandImageKeys]), kept)
	}
	if len(in.PhotoURLs) > 0 {
		meta["photo_urls"] = in.PhotoURLs
	}
	if cats := restrictedCategories(brief.Title, str(brief.Offering["name"]), in.Prompt, in.Headline, in.Subline, in.CTA); len(cats) > 0 {
		meta["restricted_categories"] = cats
	}
	return s.insertVersion(ctx, tenantID, briefID, in.ParentVersionID, KindPoster, in.Tier, in.Format, copyFields, meta)
}

// checkDailyCap takes one of today's paid renders for the tenant (shared
// ratelimit Quota, Redis day buckets; it fails open when Redis is down). Call
// it last before the paid render is queued.
func (s *Service) checkDailyCap(ctx context.Context, tenantID uuid.UUID) error {
	// No AI credits, no paid render: refused before a render slot is taken.
	if err := s.checkCredits(ctx, tenantID); err != nil {
		return err
	}
	if s.quota == nil {
		return nil
	}
	if res, _ := s.quota.Check(ctx, tenantID.String(), "creative_renders", RendersDaily(ctx, s.db, tenantID)); res != nil && !res.Allowed {
		return ErrDailyCap
	}
	return nil
}

// checkLiveDrafts refuses a new version when the tenant already has
// maxLiveDrafts queued, rendering or waiting for review (a video ad's script
// waiting for the owner counts).
// except leaves out versions about to be replaced (a redraw's old poster).
func (s *Service) checkLiveDrafts(ctx context.Context, tenantID uuid.UUID, except ...uuid.UUID) error {
	q := s.db.CreativeVersion.Query().
		Where(creativeversion.TenantID(tenantID), creativeversion.StatusIn(StatusQueued, StatusRendering, StatusReady, StatusScriptReady))
	if len(except) > 0 {
		q = q.Where(creativeversion.IDNotIn(except...))
	}
	live, err := q.Count(ctx)
	if err != nil {
		return err
	}
	if live >= maxLiveDrafts {
		return ErrDraftLimit
	}
	return nil
}

// insertVersion adds a queued version. version_no is max+1; the unique
// (brief_id, version_no) index settles a race between two requests, and the
// loser takes the next number.
func (s *Service) insertVersion(ctx context.Context, tenantID, briefID uuid.UUID, parent *uuid.UUID, kind, tier, format string, copyFields, meta map[string]any) (*ent.CreativeVersion, error) {
	return s.insertVersionAs(ctx, tenantID, briefID, parent, kind, tier, format, "", copyFields, meta)
}

// insertVersionAs is insertVersion with the first status ("" for the default, queued). A video ad
// whose script is already written starts at script_ready, so the renderer never claims it.
func (s *Service) insertVersionAs(ctx context.Context, tenantID, briefID uuid.UUID, parent *uuid.UUID, kind, tier, format, status string, copyFields, meta map[string]any) (*ent.CreativeVersion, error) {
	meta = s.withPlay(ctx, tenantID, briefID, parent, meta)
	for attempt := 0; ; attempt++ {
		next := 1
		last, err := s.db.CreativeVersion.Query().
			Where(creativeversion.BriefID(briefID)).
			Order(ent.Desc(creativeversion.FieldVersionNo)).
			First(ctx)
		switch {
		case err == nil:
			next = last.VersionNo + 1
		case !ent.IsNotFound(err):
			return nil, err
		}
		c := s.db.CreativeVersion.Create().
			SetTenantID(tenantID).
			SetBriefID(briefID).
			SetNillableParentVersionID(parent).
			SetVersionNo(next).
			SetKind(kind).
			SetTier(tier).
			SetFormat(format).
			SetCopy(copyFields).
			SetMetadata(meta)
		if status != "" {
			c.SetStatus(status)
		}
		v, err := c.Save(ctx)
		if err == nil || !ent.IsConstraintError(err) || attempt >= 2 {
			return v, err
		}
	}
}

// ReviseInput changes a poster's words only. Nil fields keep the source's.
type ReviseInput struct {
	Headline *string `json:"headline"`
	Subline  *string `json:"subline"`
	Price    *string `json:"price"`
	CTA      *string `json:"cta"`
}

// Revise queues a text-only revision of a finished poster: the same scene with
// new words, re-composed by marketflow-ai with no generation and no charge. It
// needs the scene stored with the source poster.
func (s *Service) Revise(ctx context.Context, tenantID, sourceID uuid.UUID, in ReviseInput) (*ent.CreativeVersion, error) {
	src, err := s.version(ctx, tenantID, sourceID)
	if err != nil {
		return nil, err
	}
	copyFields := copyMap(src.Copy)
	for k, v := range map[string]*string{"headline": in.Headline, "subline": in.Subline, "price": in.Price, "cta": in.CTA} {
		if v != nil {
			copyFields[k] = strings.TrimSpace(*v)
		}
	}
	return s.reviseWords(ctx, src, copyFields, map[string]any{})
}

// reviseWords queues src's picture with the words of copyFields as a new version; meta is what the
// new version records besides.
func (s *Service) reviseWords(ctx context.Context, src *ent.CreativeVersion, copyFields, meta map[string]any) (*ent.CreativeVersion, error) {
	if err := finishedPosterOnly(src, "revised"); err != nil {
		return nil, err
	}
	scene := storedScene(src)
	if scene == "" {
		return nil, fmt.Errorf("%w: the words of this poster are part of its picture and cannot be changed; make a new version instead", ErrConflict)
	}
	for _, k := range []string{"headline", "subline", "price", "cta"} {
		if len(str(copyFields[k])) > maxCopyLen {
			return nil, invalid(fmt.Sprintf("poster text is limited to %d characters per line", maxCopyLen))
		}
	}
	copyFields["subline"] = s.ppbPosterLine(ctx, src.TenantID, src.BriefID, str(copyFields["subline"]))
	if err := s.checkLiveDrafts(ctx, src.TenantID); err != nil {
		return nil, err
	}
	meta["recompose"], meta["scene_url"] = true, scene
	if cats := restrictedCategories(str(src.Copy["prompt"]), str(copyFields["headline"]), str(copyFields["subline"]), str(copyFields["cta"])); len(cats) > 0 {
		meta["restricted_categories"] = cats
	}
	return s.insertVersion(ctx, src.TenantID, src.BriefID, &src.ID, KindPoster, src.Tier, src.Format, copyFields, meta)
}

// finishedPosterOnly refuses anything but a finished poster; use names the action for the error.
func finishedPosterOnly(src *ent.CreativeVersion, use string) error {
	if src.Kind != KindPoster || (src.Status != StatusReady && src.Status != StatusApproved && src.Status != StatusSuperseded) {
		return fmt.Errorf("%w: only a finished poster can be %s", ErrConflict, use)
	}
	return nil
}

// storedScene is a poster's picture without its words, "" when it has none (an uploaded poster).
func storedScene(src *ent.CreativeVersion) string {
	scene := str(src.Metadata["scene_url"])
	for _, a := range src.Edges.Assets {
		if a.Kind == AssetScene {
			scene = a.URL
		}
	}
	return scene
}

// Extend keeps a draft waiting for review for 7 days from when it was made,
// once (the sprint plan's single extension).
func (s *Service) Extend(ctx context.Context, tenantID, id uuid.UUID) (*ent.CreativeVersion, error) {
	v, err := s.version(ctx, tenantID, id)
	if err != nil {
		return nil, err
	}
	if v.Status != StatusReady {
		return nil, fmt.Errorf("%w: only a draft waiting for review can be extended", ErrConflict)
	}
	if _, done := v.Metadata["extended_at"]; done {
		return nil, fmt.Errorf("%w: a draft can be extended once", ErrConflict)
	}
	until := v.CreatedAt.Add(extendedTTL)
	err = withTx(ctx, s.db, func(tx *ent.Tx) error {
		meta := copyMap(v.Metadata)
		meta["extended_at"] = s.nowFn().UTC().Format(time.RFC3339)
		if err := tx.CreativeVersion.UpdateOneID(v.ID).SetMetadata(meta).Exec(ctx); err != nil {
			return err
		}
		return tx.CreativeAsset.Update().
			Where(creativeasset.VersionID(v.ID), creativeasset.PurgedAtIsNil(), creativeasset.ExpiresAtNotNil()).
			SetExpiresAt(until).
			Exec(ctx)
	})
	if err != nil {
		return nil, err
	}
	return s.version(ctx, tenantID, id)
}

func (s *Service) version(ctx context.Context, tenantID, id uuid.UUID) (*ent.CreativeVersion, error) {
	return s.db.CreativeVersion.Query().
		Where(creativeversion.ID(id), creativeversion.TenantID(tenantID)).
		WithAssets(func(a *ent.CreativeAssetQuery) { a.Where(creativeasset.PurgedAtIsNil()) }).
		Only(ctx)
}

// GetVersion returns one version with its live files.
func (s *Service) GetVersion(ctx context.Context, tenantID, id uuid.UUID) (*ent.CreativeVersion, error) {
	return s.version(ctx, tenantID, id)
}

// Approve keeps a ready version: its files stop expiring, and the brief's other
// drafts waiting for review are superseded (their files go after a day).
func (s *Service) Approve(ctx context.Context, tenantID, id uuid.UUID, by *uuid.UUID) (*ent.CreativeVersion, error) {
	return s.ApproveWithReason(ctx, tenantID, id, by, "")
}

// Discard rejects a ready or failed version; the next hourly purge deletes its files.
func (s *Service) Discard(ctx context.Context, tenantID, id uuid.UUID) (*ent.CreativeVersion, error) {
	v, err := s.decide(ctx, tenantID, id, StatusRejected, nil)
	if err != nil {
		return nil, err
	}
	// A Studio discard follows the same rule as a WhatsApp one (owner 2026-11-19): kept for the
	// tenant's window (DiscardWindow), then hard deleted; the brief moves to archived once it has
	// no live version left.
	if _, err := s.MarkDiscarded(ctx, tenantID, id, s.DiscardWindow(ctx, tenantID)); err != nil {
		return nil, err
	}
	s.archiveIfDone(ctx, tenantID, v.BriefID)
	s.inputs.recycleLater(tenantID)
	return v, nil
}

// approvalChannel is where an approval came from (metadata.approval.channel).
type approvalChannel string

// ApprovalVetoWindow marks an autopilot video approved because its veto window passed without a
// veto: no person approved it, and the evidence says so.
const ApprovalVetoWindow approvalChannel = "veto_window_elapsed"

// ApprovalWhatsApp marks a video approved by its owner or admin on WhatsApp (Approve and post,
// Sprint 17): a single-use code bound to the run, the user and the verified number was redeemed.
const ApprovalWhatsApp approvalChannel = "whatsapp"

// ApproveFromWhatsApp approves a version waiting for review for the user who tapped Approve and
// post on WhatsApp, with the same transaction, PPB hold and evidence as the Studio's Approve.
// A version already approved is returned as it is.
func (s *Service) ApproveFromWhatsApp(ctx context.Context, tenantID, id, by uuid.UUID) (*ent.CreativeVersion, error) {
	v, err := s.version(ctx, tenantID, id)
	if err != nil {
		return nil, err
	}
	if v.Status == StatusApproved {
		return v, nil
	}
	return s.decideVia(ctx, tenantID, id, StatusApproved, &by, ApprovalWhatsApp, "")
}

func (s *Service) decide(ctx context.Context, tenantID, id uuid.UUID, status string, by *uuid.UUID) (*ent.CreativeVersion, error) {
	return s.decideVia(ctx, tenantID, id, status, by, "portal", "")
}

// decideVia moves a version out of review in one transaction: the status change is
// conditional on the version still being in review, so two clicks agree. reason is why the owner
// approves an ad the compliance gate has a doubt about.
func (s *Service) decideVia(ctx context.Context, tenantID, id uuid.UUID, status string, by *uuid.UUID, channel approvalChannel, reason string) (*ent.CreativeVersion, error) {
	now := s.nowFn()
	from := []string{StatusReady}
	if status == StatusRejected {
		from = append(from, StatusFailed, StatusScriptReady)
	}
	if status == StatusApproved {
		v, err := s.version(ctx, tenantID, id)
		if err != nil {
			return nil, err
		}
		if err := checkFace(ctx, s.db, v, s.nowFn); err != nil {
			return nil, err
		}
		// An approved version's files are kept: they count toward the plan's kept files (plan M3).
		if s.library != nil && v.Status != StatusApproved {
			var files int
			var bytes int64
			for _, a := range v.Edges.Assets {
				if a.Kind == "image" || a.Kind == "video" {
					files, bytes = files+1, bytes+a.Bytes
				}
			}
			if err := s.library.Check(ctx, tenantID, files, bytes, false); err != nil {
				return nil, err
			}
		}
		// Last, because reading the words takes a moment and the checks above do not.
		if err := s.checkWords(ctx, v, by, channel, reason); err != nil {
			return nil, err
		}
	}
	// A pharmacy's medicine ad stays a draft until its PPB approval reference is entered (ppb_approval.go).
	ppb, err := s.ppbHold(ctx, tenantID, id, status)
	if err != nil {
		return nil, err
	}
	tx, err := s.db.Tx(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	u := tx.CreativeVersion.Update().
		Where(creativeversion.ID(id), creativeversion.TenantID(tenantID), creativeversion.StatusIn(from...)).
		SetStatus(status)
	if status == StatusApproved {
		u.SetApprovedAt(now).SetNillableApprovedBy(by)
	}
	n, err := u.Save(ctx)
	if err != nil {
		return nil, err
	}
	if n == 0 {
		exists, err := tx.CreativeVersion.Query().Where(creativeversion.ID(id), creativeversion.TenantID(tenantID)).Exist(ctx)
		if err != nil {
			return nil, err
		}
		if !exists {
			return nil, &ent.NotFoundError{}
		}
		return nil, fmt.Errorf("%w: only a version waiting for review can be %s", ErrConflict, status)
	}
	a := tx.CreativeAsset.Update().Where(creativeasset.VersionID(id), creativeasset.PurgedAtIsNil())
	if status == StatusApproved {
		a.ClearExpiresAt()
	} else {
		a.SetExpiresAt(now)
	}
	if _, err := a.Save(ctx); err != nil {
		return nil, err
	}
	if status == StatusApproved {
		if err := recordApproval(ctx, tx, id, by, now, channel); err != nil {
			return nil, err
		}
		if err := stampPPBApproval(ctx, tx, id, ppb); err != nil {
			return nil, err
		}
		if err := supersedeSiblings(ctx, tx, id, now.Add(supersededTTL)); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return s.version(ctx, tenantID, id)
}

// recordApproval keeps the approval evidence (gate G5): who approved, where,
// when, and the checksum of exactly the file they saw (the poster image or the
// motion poster clip), so a later dispute can show which one was approved.
func recordApproval(ctx context.Context, tx *ent.Tx, id uuid.UUID, by *uuid.UUID, at time.Time, channel approvalChannel) error {
	v, err := tx.CreativeVersion.Get(ctx, id)
	if err != nil {
		return err
	}
	evidence := map[string]any{"channel": string(channel), "at": at.UTC().Format(time.RFC3339)}
	if by != nil {
		evidence["user_id"] = by.String()
	}
	if img, err := tx.CreativeAsset.Query().
		Where(creativeasset.VersionID(id), creativeasset.KindIn(AssetImage, AssetVideo), creativeasset.PurgedAtIsNil()).
		First(ctx); err == nil {
		evidence["asset_id"], evidence["sha256"] = img.ID.String(), img.Sha256
	}
	meta := copyMap(v.Metadata)
	meta["approval"] = evidence
	return tx.CreativeVersion.UpdateOneID(id).SetMetadata(meta).Exec(ctx)
}

// supersedeSiblings retires the other drafts of the same kind in the approved
// version's brief and brings their files' expiry forward to until (never later
// than it was). Approving a motion poster leaves the poster drafts alone.
func supersedeSiblings(ctx context.Context, tx *ent.Tx, approvedID uuid.UUID, until time.Time) error {
	v, err := tx.CreativeVersion.Get(ctx, approvedID)
	if err != nil {
		return err
	}
	siblings, err := tx.CreativeVersion.Query().
		Where(creativeversion.BriefID(v.BriefID), creativeversion.IDNEQ(approvedID), creativeversion.KindEQ(v.Kind),
			creativeversion.StatusEQ(StatusReady)).
		IDs(ctx)
	if err != nil || len(siblings) == 0 {
		return err
	}
	if err := tx.CreativeVersion.Update().
		Where(creativeversion.IDIn(siblings...), creativeversion.StatusEQ(StatusReady)).
		SetStatus(StatusSuperseded).
		Exec(ctx); err != nil {
		return err
	}
	return tx.CreativeAsset.Update().
		Where(creativeasset.VersionIDIn(siblings...), creativeasset.PurgedAtIsNil(),
			creativeasset.Or(creativeasset.ExpiresAtIsNil(), creativeasset.ExpiresAtGT(until))).
		SetExpiresAt(until).
		Exec(ctx)
}

// WithLibrary checks each approval against the plan's kept-file limits (plan M3).
func (s *Service) WithLibrary(g *library.Guard) *Service {
	s.library = g
	return s
}

// WithCrossShare lets the Studio use Google-made pictures in the next ads and posts on a plan that
// shares them with Meta and TikTok (plan M2, adtier.CrossShare).
func (s *Service) WithCrossShare(has func(ctx context.Context, tenantID uuid.UUID) bool) *Service {
	s.crossShare = has
	return s
}

// WithAssetPicker gives video ads made without the picker the picker's own choice.
func (s *Service) WithAssetPicker(pick func(ctx context.Context, tenantID, briefID uuid.UUID) (photos, clips []string)) *Service {
	s.pickAssets = pick
	return s
}
