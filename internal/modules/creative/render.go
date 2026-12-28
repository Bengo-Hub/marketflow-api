package creative

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	sharedcache "github.com/Bengo-Hub/cache"
	"github.com/Bengo-Hub/httpware"
	"github.com/Bengo-Hub/httpware/objectstore"
	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/creativebrief"
	"github.com/bengobox/marketflow-api/internal/ent/creativeversion"
	"github.com/bengobox/marketflow-api/internal/modules/brandimages"
	"github.com/bengobox/marketflow-api/internal/modules/marketingos"
	"github.com/google/uuid"
	"go.uber.org/zap"
)

const (
	// renderTimeout sits above marketflow-ai's own 240 s poster budget.
	renderTimeout = 270 * time.Second
	// staleAfter re-queues a version whose renderer died mid-call.
	staleAfter = 5 * time.Minute
	// maxAttempts bounds re-queues; the charge key render:<version_id> keeps a
	// retry from charging twice.
	maxAttempts  = 3
	renderBatch  = 6
	renderWorker = 3
)

// Renderer makes queued poster versions by calling marketflow-ai. Every worker
// replica runs one; a conditional status update claims each version for exactly
// one of them.
type Renderer struct {
	db         *ent.Client
	aiBaseURL  string
	serviceKey string
	hc         *http.Client
	logger     *zap.Logger
	nowFn      func() time.Time
	interval   time.Duration
	// brandLinks signs the tenant's brand images for a render; nil sends none.
	brandLinks *brandimages.Linker
	// osTurn tells a WhatsApp requester about a video made from their Marketing Manager turn
	// (os_turn.go); nil tells nobody.
	osTurn OSTurnNotifier
	// facts and pages read the business's address, contacts and website pages (place.go).
	facts FactsSource
	pages marketingos.PageReader
	// autopilot carries an autopilot agent's video on after each step in veto-window mode
	// (autopilot_hook.go); nil leaves every video for a person.
	autopilot AutopilotHook
	// cardKit resolves the lead page an end card shows (card_link.go); nil shows none.
	cardKit *PostKit
	// uploads signs an uploaded original for its encode (upload.go); nil fails such a version.
	uploads *objectstore.Store
	// storage holds new video work while the bucket is over the hold level (storage_hold.go).
	storage storageGauge
	// inputs marks a finished version's device uploads used and recycles (input_recycle.go).
	inputs *InputRecycler
	// sceneChanged renders a finished video's revision once its changed still is ready
	// (scene_change.go); nil leaves it waiting for the owner.
	sceneChanged func(ctx context.Context, tenantID, versionID uuid.UUID, by string)
}

// WithBrandImages lets renders use the tenant's brand images next to an offering's photos.
func (r *Renderer) WithBrandImages(l *brandimages.Linker) *Renderer {
	r.brandLinks = l
	return r
}

// withBrandPhotos tops photos up to limit with signed links to the tenant's current brand images.
func (r *Renderer) withBrandPhotos(ctx context.Context, tenantID uuid.UUID, photos []string, limit int) []string {
	if r.brandLinks == nil || len(photos) >= limit {
		return photos
	}
	t, err := r.db.Tenant.Get(ctx, tenantID)
	if err != nil {
		return photos
	}
	// A logo is never a poster reference: the image model would paint it in, and a tenant's
	// library can hold other businesses' logos (a software house shows its clients').
	// A picture recorded as a person's consent is for the presenter only (faces.go).
	faces := brandimages.FaceImages(t.Metadata)
	var keys []string
	for _, img := range brandimages.Read(t.Metadata) {
		if len(photos)+len(keys) >= limit {
			break
		}
		if brandimages.Usable(img.Key, tenantID) && !brandimages.NeverFrame(img) && !faces[img.ID] {
			keys = append(keys, img.Key)
		}
	}
	links := r.brandLinks.Links(tenantID, keys)
	return append(append([]string{}, photos...), links...)
}

// NewRenderer builds a Renderer.
func NewRenderer(db *ent.Client, aiBaseURL, serviceKey string, logger *zap.Logger) *Renderer {
	return &Renderer{db: db, aiBaseURL: strings.TrimSuffix(aiBaseURL, "/"), serviceKey: serviceKey,
		hc: &http.Client{Timeout: renderTimeout}, logger: logger.Named("creative.render"),
		nowFn: time.Now, interval: 10 * time.Second}
}

// Run polls the render queue until ctx ends.
func (r *Renderer) Run(ctx context.Context) {
	if r.aiBaseURL == "" {
		r.logger.Warn("creative renderer off: no marketflow-ai URL")
		return
	}
	t := time.NewTicker(r.interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			r.Tick(ctx)
		}
	}
}

// Tick recovers stale renders, checks media jobs with no news, then works
// through one batch: a poster is made here; a motion poster or a video ad's
// render only starts its job in marketflow-ai; a video ad's script is written.
func (r *Renderer) Tick(ctx context.Context) {
	r.recoverStale(ctx)
	r.expireUploads(ctx)
	r.pollJobs(ctx)
	q := r.db.CreativeVersion.Query().Where(creativeversion.StatusEQ(StatusQueued))
	// Over the storage hold level, video work waits unclaimed for the purge while posters keep
	// going; leaving the videos out of the batch keeps them from crowding the posters out
	// (storage_hold.go).
	if r.storageFull(ctx) {
		q = q.Where(creativeversion.KindNotIn(KindVideo, KindVideoAd))
	}
	queued, err := q.
		Order(ent.Asc(creativeversion.FieldCreatedAt)).
		Limit(renderBatch).
		All(ctx)
	if err != nil {
		r.logger.Warn("render queue read failed", zap.Error(err))
		return
	}
	sem := make(chan struct{}, renderWorker)
	done := make(chan struct{}, len(queued))
	for _, v := range queued {
		sem <- struct{}{}
		go func(v *ent.CreativeVersion) {
			defer func() { <-sem; done <- struct{}{} }()
			defer sharedcache.Recover(r.logger, "render", zap.String("version", v.ID.String()))
			if !r.claim(ctx, v.ID) {
				return
			}
			switch {
			case v.Kind == KindVideo && isUpload(v):
				r.startTranscode(ctx, v)
			case v.Kind == KindVideo:
				r.startClip(ctx, v)
			case v.Kind == KindVideoAd && stage(v) == StageRender:
				r.startAd(ctx, v)
			case v.Kind == KindVideoAd && stage(v) == StageStoryboard:
				r.startStoryboard(ctx, v)
			case v.Kind == KindVideoAd:
				r.writeScript(ctx, v)
			default:
				r.render(ctx, v)
			}
		}(v)
	}
	for range queued {
		<-done
	}
}

// claim moves a version from queued to rendering; false when another replica won.
func (r *Renderer) claim(ctx context.Context, id uuid.UUID) bool {
	n, err := r.db.CreativeVersion.Update().
		Where(creativeversion.ID(id), creativeversion.StatusEQ(StatusQueued)).
		SetStatus(StatusRendering).
		Save(ctx)
	return err == nil && n == 1
}

// recoverStale re-queues the synchronous steps (a poster, a video ad's script)
// left behind by a replica that stopped, and fails those that already used
// their attempts. Media jobs run in marketflow-ai and are settled by pollJobs.
func (r *Renderer) recoverStale(ctx context.Context) {
	stale, err := r.db.CreativeVersion.Query().
		Where(creativeversion.StatusEQ(StatusRendering), creativeversion.KindIn(KindPoster, KindVideoAd),
			creativeversion.UpdatedAtLT(r.nowFn().Add(-staleAfter))).
		Limit(50).
		All(ctx)
	if err != nil {
		return
	}
	for _, v := range stale {
		if v.Kind == KindVideoAd && stage(v) == StageRender {
			continue // a media job: pollJobs has it
		}
		attempts := intOf(v.Metadata["attempts"])
		u := r.db.CreativeVersion.Update().
			Where(creativeversion.ID(v.ID), creativeversion.StatusEQ(StatusRendering), creativeversion.UpdatedAt(v.UpdatedAt))
		if attempts >= maxAttempts {
			u.SetStatus(StatusFailed).SetError("it took too long; try again")
		} else {
			u.SetStatus(StatusQueued)
		}
		_, _ = u.Save(ctx)
	}
}

// posterCall is marketflow-ai's POST /api/v1/internal/creative/poster body.
type posterCall struct {
	TenantID  string `json:"tenant_id"`
	VersionID string `json:"version_id"`
	// Attempt is this version's poster attempt: marketflow-ai charges a later attempt under its
	// own key, so a poster made again after a refunded failure is paid for.
	Attempt   int      `json:"attempt,omitempty"`
	Prompt    string   `json:"prompt"`
	PhotoURLs []string `json:"photo_urls,omitempty"`
	Format    string   `json:"format"`
	Tier      string   `json:"tier"`
	Palette   []string `json:"palette,omitempty"`
	Accent    string   `json:"accent,omitempty"`
	LogoURL   string   `json:"logo_url,omitempty"`
	Headline  string   `json:"headline,omitempty"`
	Subline   string   `json:"subline,omitempty"`
	Price     string   `json:"price,omitempty"`
	CTA       string   `json:"cta,omitempty"`
	Charge    bool     `json:"charge"`
	// SceneURL makes it a text-only revision over that stored scene (free).
	SceneURL string `json:"scene_url,omitempty"`
	// TextCard asks for a branded text card: the words on the brand's colours, no image model,
	// never a charge (text_card.go).
	TextCard bool `json:"text_card,omitempty"`
	// Contacts are the real ways to reach the business, drawn with icons (place.go); Brand and
	// Place tell the self-review whose poster it is and where the business is.
	Contacts []contact `json:"contacts,omitempty"`
	Brand    string    `json:"brand,omitempty"`
	Place    string    `json:"place,omitempty"`
	// LogoPlate is how the logo is backed (logo_plate.go).
	LogoPlate logoPlate `json:"logo_plate"`
	// LocalCues are the same local cue rules a video's scenes get (cues.go): trade marks in neutral
	// words, the realism line and the country's road rule, so a poster scene is held to them too.
	LocalCues *localCues `json:"local_cues,omitempty"`
	// Layout, Points and AccentWord pick the compositor's layout (poster_layout.go); Audience is
	// who the offering is for, shown in the scene (decisions log 164).
	Layout     string   `json:"layout,omitempty"`
	Points     []string `json:"points,omitempty"`
	AccentWord string   `json:"accent_word,omitempty"`
	Audience   string   `json:"audience,omitempty"`
	// People is the brand market's people (cast_look.go).
	People string `json:"people,omitempty"`
	// OfferingFacts is the brief's offering (offering_facts.go), for the words check.
	OfferingFacts string `json:"offering_facts,omitempty"`
	// Language is the brief's ad language (en, sw or mix).
	Language string `json:"language,omitempty"`
	// HeadlineVariants are scored with the hook scorer and the best one is drawn (story covers,
	// story_cover.go); the reply names it.
	HeadlineVariants []string `json:"headline_variants,omitempty"`
}

// posterReply is its 200 answer.
type posterReply struct {
	Poster struct {
		URL       string         `json:"url"`
		Key       string         `json:"key"`
		Width     int            `json:"width"`
		Height    int            `json:"height"`
		Bytes     int            `json:"bytes"`
		SHA256    string         `json:"sha256"`
		Route     string         `json:"route"`
		CostUSD   float64        `json:"cost_usd"`
		SourceURL string         `json:"source_url"`
		SceneKey  string         `json:"scene_key"`
		SceneURL  string         `json:"scene_url"`
		Attempts  int            `json:"attempts"`
		Review    map[string]any `json:"review"`
	} `json:"poster"`
	CreditsCharged int `json:"credits_charged"`
	// Headline and HeadlineScores come back when headline variants were scored.
	Headline       string           `json:"headline,omitempty"`
	HeadlineScores []map[string]any `json:"headline_scores,omitempty"`
}

// errNoCredits is a 402 from marketflow-ai: not retried.
var errNoCredits = errors.New("not enough AI credits for this poster")

// errSceneGone is a 410 on a text-only revision: the scene was purged.
var errSceneGone = errors.New("the original image is no longer stored; make a new poster")

func (r *Renderer) render(ctx context.Context, v *ent.CreativeVersion) {
	meta := copyMap(v.Metadata)
	meta["attempts"] = intOf(meta["attempts"]) + 1
	_, _ = r.db.CreativeVersion.UpdateOneID(v.ID).SetMetadata(meta).Save(ctx)

	call := posterCall{TenantID: v.TenantID.String(), VersionID: v.ID.String(), Format: v.Format, Tier: v.Tier,
		Prompt: str(v.Copy["prompt"]), Headline: str(v.Copy["headline"]), Subline: str(v.Copy["subline"]),
		Price: str(v.Copy["price"]), CTA: str(v.Copy["cta"]), PhotoURLs: strs(meta["photo_urls"]), Charge: true,
		Attempt: intOf(meta["attempts"])}
	call.Layout, call.Points, call.AccentWord = cleanPosterLayout(str(v.Copy["layout"]), strs(v.Copy["points"]), str(v.Copy["accent_word"]))
	if recompose, _ := meta["recompose"].(bool); recompose {
		call.SceneURL, call.Charge = str(meta["scene_url"]), false
	} else {
		call.HeadlineVariants = strs(meta[metaHeadlineVariants])
	}
	// A text card is drawn from the brand alone: no scene, no photos, no charge (text_card.go).
	textCard, _ := meta[MetaTextCard].(bool)
	if textCard && call.SceneURL == "" {
		call.TextCard, call.Charge = true, false
	}
	b, berr := r.db.CreativeBrief.Query().Where(creativebrief.ID(v.BriefID)).Only(ctx)
	if berr == nil {
		brand, _ := b.Metadata["brand"].(map[string]any)
		call.Accent, call.Palette = str(brand["accent"]), strs(brand["palette"])
		call.Audience = excerpt(strings.TrimSpace(b.Audience), 160)
		call.People = castLookFor(ctx, r.db, v.TenantID)
		call.OfferingFacts = briefFacts(b)
		// The words the compositor adds itself (the DM note's lead) follow the ad's language.
		call.Language = b.Language
		if len(call.PhotoURLs) == 0 && len(strs(meta[metaBrandImageKeys])) == 0 && meta[metaCover] == nil {
			call.PhotoURLs = strs(b.Offering["photo_urls"])
		}
	} else {
		b = nil
	}
	var offering map[string]any
	if b != nil {
		offering = b.Offering
	}
	place := r.resolvePlace(ctx, v.TenantID, offering, false)
	call.Contacts, call.Brand, call.Place = place.Contacts, place.Brand, place.Line()
	call.LogoURL = brandLogo(ctx, r.db, v.TenantID, b)
	call.LogoPlate = logoPlateFor(ctx, r.db, v.TenantID, b)
	call.LocalCues = localCuesFor(ctx, r.db, v.TenantID)
	// A text-only revision reuses its stored scene and needs no photos; nor does a text card. A
	// story cover is drawn from its cast alone (story_cover.go), so no shop or product picture joins.
	if call.SceneURL == "" && !call.TextCard && meta[metaCover] == nil {
		if chosen := strs(meta[metaBrandImageKeys]); len(chosen) > 0 {
			// The owner ticked these brand pictures in the picker: only they are added.
			if room := maxPhotos - len(call.PhotoURLs); room < len(chosen) {
				chosen = chosen[:max(room, 0)]
			}
			if r.brandLinks != nil {
				call.PhotoURLs = append(append([]string{}, call.PhotoURLs...), r.brandLinks.Links(v.TenantID, chosen)...)
			}
		} else {
			call.PhotoURLs = r.withBrandPhotos(ctx, v.TenantID, call.PhotoURLs, maxPhotos)
		}
	}

	reply, err := r.call(ctx, call)
	if err != nil {
		r.fail(ctx, v.ID, meta, err)
		return
	}
	p := reply.Poster
	delete(meta, MetaCopyReview) // the words passed this time
	meta["route"], meta["cost_usd"], meta["provider_attempts"] = p.Route, p.CostUSD, p.Attempts
	if len(p.Review) > 0 {
		meta["review"] = p.Review
	}
	if p.SourceURL != "" {
		meta["scene_url"] = p.SourceURL
	}
	// The scored headline is the one drawn: the copy follows it so a text edit starts from it.
	var copyFields map[string]any
	if reply.Headline != "" && len(reply.HeadlineScores) > 0 {
		meta[metaHeadlineScores] = reply.HeadlineScores
		copyFields = copyMap(v.Copy)
		copyFields["headline"] = reply.Headline
	}
	expires := r.nowFn().Add(DraftTTL)
	err = withTx(ctx, r.db, func(tx *ent.Tx) error {
		if _, err := tx.CreativeAsset.Create().
			SetTenantID(v.TenantID).SetVersionID(v.ID).SetKind(AssetImage).
			SetStorageKey(p.Key).SetURL(p.URL).SetBytes(int64(p.Bytes)).
			SetWidth(p.Width).SetHeight(p.Height).SetSha256(p.SHA256).
			SetExpiresAt(expires).
			Save(ctx); err != nil {
			return err
		}
		// The clean scene lives and is purged with the draft, like the poster.
		if p.SceneKey != "" && p.SceneURL != "" {
			if _, err := tx.CreativeAsset.Create().
				SetTenantID(v.TenantID).SetVersionID(v.ID).SetKind(AssetScene).
				SetStorageKey(p.SceneKey).SetURL(p.SceneURL).SetExpiresAt(expires).
				Save(ctx); err != nil {
				return err
			}
		}
		upd := tx.CreativeVersion.UpdateOneID(v.ID).
			SetStatus(StatusReady).SetCredits(reply.CreditsCharged).SetMetadata(meta).ClearError()
		if copyFields != nil {
			upd.SetCopy(copyFields)
		}
		return upd.Exec(ctx)
	})
	if err != nil {
		r.logger.Error("poster made but not recorded", zap.String("version_id", v.ID.String()), zap.Error(err))
		return // stays rendering; recoverStale re-queues it and the charge key stops a double charge
	}
	r.logger.Info("poster ready", zap.String("version_id", v.ID.String()), zap.String("route", p.Route))
	// The device uploads the poster used are marked used, and recycled over the level (input_recycle.go).
	r.inputs.MarkUsed(ctx, v)
}

func (r *Renderer) call(ctx context.Context, body posterCall) (*posterReply, error) {
	buf, _ := json.Marshal(body)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.aiBaseURL+"/api/v1/internal/creative/poster", bytes.NewReader(buf))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(httpware.HeaderAPIKey, r.serviceKey)
	req.Header.Set("X-Tenant-ID", body.TenantID)
	resp, err := r.hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	switch {
	case resp.StatusCode == http.StatusPaymentRequired:
		return nil, errNoCredits
	case resp.StatusCode == http.StatusGone:
		return nil, errSceneGone
	case resp.StatusCode == http.StatusUnprocessableEntity:
		var cr copyReviewError
		if json.Unmarshal(data, &cr) == nil && cr.Code == "copy_review" && cr.Message != "" {
			return nil, &cr
		}
		return nil, fmt.Errorf("marketflow-ai %d: %s", resp.StatusCode, http.StatusText(resp.StatusCode))
	case resp.StatusCode != http.StatusOK:
		var e struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(data, &e)
		if e.Error == "" {
			e.Error = http.StatusText(resp.StatusCode)
		}
		return nil, fmt.Errorf("marketflow-ai %d: %s", resp.StatusCode, e.Error)
	}
	var out posterReply
	if err := json.Unmarshal(data, &out); err != nil || out.Poster.URL == "" || out.Poster.Key == "" {
		return nil, fmt.Errorf("marketflow-ai sent an unreadable poster reply")
	}
	return &out, nil
}

// copyReviewError is marketflow-ai's 422 copy_review: the poster's words failed the team's
// marketing-laws review before anything was made or charged (owner, 2026-12-03). The message is
// shown to the owner as it is; the honest lines are kept on the version for the Studio to offer.
type copyReviewError struct {
	Code    string         `json:"code"`
	Message string         `json:"error"`
	Claim   string         `json:"claim"`
	Honest  map[string]any `json:"honest"`
}

func (e *copyReviewError) Error() string { return e.Message }

// MetaCopyReview is the version metadata key of a failed poster words review: the failing claim
// and the suggested honest headline, subline and cta.
const MetaCopyReview = "copy_review"

// fail records why a render did not finish. marketflow-ai already refunded.
func (r *Renderer) fail(ctx context.Context, id uuid.UUID, meta map[string]any, err error) {
	msg := "the poster could not be made right now; nothing was charged"
	var cr *copyReviewError
	switch {
	case errors.Is(err, errNoCredits) || errors.Is(err, errSceneGone):
		msg = err.Error()
	case errors.As(err, &cr):
		msg = excerpt(cr.Message, 600)
		meta[MetaCopyReview] = map[string]any{"claim": cr.Claim, "honest": cr.Honest}
	}
	r.logger.Warn("poster failed", zap.String("version_id", id.String()), zap.Error(err))
	_ = r.db.CreativeVersion.UpdateOneID(id).SetStatus(StatusFailed).SetError(msg).SetMetadata(meta).Exec(ctx)
}

func withTx(ctx context.Context, db *ent.Client, fn func(*ent.Tx) error) error {
	tx, err := db.Tx(ctx)
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

func copyMap(m map[string]any) map[string]any {
	out := make(map[string]any, len(m)+4)
	for k, v := range m {
		out[k] = v
	}
	return out
}

func str(v any) string {
	s, _ := v.(string)
	return s
}

func strs(v any) []string {
	switch t := v.(type) {
	case []string:
		return t
	case []any:
		out := make([]string, 0, len(t))
		for _, x := range t {
			if s, ok := x.(string); ok && s != "" {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

func intOf(v any) int {
	switch t := v.(type) {
	case int:
		return t
	case float64:
		return int(t)
	}
	return 0
}
