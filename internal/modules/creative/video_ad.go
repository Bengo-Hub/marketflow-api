package creative

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/creativebrief"
	"github.com/bengobox/marketflow-api/internal/ent/creativeversion"
	"github.com/bengobox/marketflow-api/internal/ent/knowledgebaseentry"
	"github.com/bengobox/marketflow-api/internal/ent/testimonial"
	"github.com/bengobox/marketflow-api/internal/modules/brandimages"
	"github.com/bengobox/marketflow-api/internal/modules/marketingos"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
	"github.com/google/uuid"
	"go.uber.org/zap"
)

// A template video ad is made in two steps, so the owner sees and can edit the
// words before any render is paid for:
//  1. script: the worker asks marketflow-ai's Content Creator for a script
//     (1 credit, reviewed for compliance there); the version waits as
//     script_ready with the script in its copy;
//  2. render: after the owner's edits, the worker starts marketflow-ai's ad
//     job (the voice-over, the owner's photos and footage, captions, the end
//     card), and the result is pushed back like a motion poster's (jobs.go).
// Everything lives in the version's copy and metadata: no schema change.

// Video ad stages (metadata.stage).
const (
	StageScript     = "script"
	StageStoryboard = "storyboard"
	StageRender     = "render"
)

// Video ad kinds (metadata.video_kind): the studio's video tiers.
const (
	VideoTemplate         = "template"
	VideoPresenter        = "presenter"
	VideoPresenterPremium = "presenter_premium"
)

// videoKind is a video ad's kind; ads made before kinds are template ads.
func videoKind(v *ent.CreativeVersion) string {
	if k := str(v.Metadata["video_kind"]); k != "" {
		return k
	}
	return VideoTemplate
}

func isPresenter(kind string) bool { return kind == VideoPresenter || kind == VideoPresenterPremium }

// Video ad limits.
const (
	minAdSeconds      = 15
	maxAdSeconds      = 60
	maxAdPhotos       = 8
	maxAdFootage      = 4
	maxAdScenes       = 12
	maxAdVoiceChars   = 900 // marketflow-ai's limit for about 60 seconds
	maxSceneVoice     = 400
	maxSceneCaption   = 120
	maxPresenterVoice = 200 // marketflow-ai's limit for one presenter scene (about 14 s)
	maxSceneVisual    = 300
	scriptCallTimeout = 110 * time.Second // marketflow-ai answers within 90 s
)

var (
	adFormats    = map[string]bool{"1920x1080": true, "1080x1080": true, "1080x1350": true, "1080x1920": true}
	adDeliveries = map[string]bool{"": true, "ad": true, "ugc": true, "kids": true, "story": true, "info": true}
	// adShots are the shots a template ad renders; a presenter ad adds "presenter".
	adShots    = map[string]bool{"product_clip": true, "product_scene": true, "b_roll": true, "owner_footage": true, "end_card": true}
	videoKinds = map[string]bool{"": true, VideoTemplate: true, VideoPresenter: true, VideoPresenterPremium: true}
)

// stage is a video ad version's step; a version made before stages counts as
// the script step.
func stage(v *ent.CreativeVersion) string {
	if s := str(v.Metadata["stage"]); s != "" {
		return s
	}
	return StageScript
}

// VideoAdInput asks for a template video ad of a brief's offering.
type VideoAdInput struct {
	Format      string `json:"format"`   // default the tenant's video_format, else the platform's (1920x1080)
	Seconds     int    `json:"seconds"`  // 15 to 60, default 30
	Language    string `json:"language"` // en or sw; default the brief's
	Tier        string `json:"tier"`     // standard (default) or premium
	Voice       string `json:"voice"`    // a voice id or name; "" picks the best for the delivery
	Delivery    string `json:"delivery"` // ad (default) | ugc | kids | story | info
	VoiceGender string `json:"voice_gender"`
	VoiceAccent string `json:"voice_accent"` // e.g. african, kenyan, nigerian
	// Kind is the video type: template (default), presenter or presenter_premium.
	Kind string `json:"kind"`
	// AudioMode is music (no narrator, the default) or music_voice (audio_mode.go).
	AudioMode string `json:"audio_mode"`
	// ActorPrompt describes the presenter for a new actor (presenter types); the brief's
	// actor is kept once it exists.
	ActorPrompt string `json:"actor_prompt"`
	// FaceID is one of the tenant's live brand faces, the presenter's look (faces.go).
	FaceID      string   `json:"face_id"`
	PhotoURLs   []string `json:"photo_urls"`   // default: the offering's photos
	FootageURLs []string `json:"footage_urls"` // the owner's clips
	// The end card's words; empty fields come from the offering.
	Headline string `json:"headline"`
	Subline  string `json:"subline"`
	Price    string `json:"price"`
	CTA      string `json:"cta"`
	// MusicURL is an optional music bed under the voice. MusicLicensed is the owner's
	// confirmation that the track may be used in ads; a link without it is refused.
	MusicURL      string `json:"music_url"`
	MusicLicensed bool   `json:"music_licensed"`
	// Script is a script already written and reviewed by the Marketing Manager's team (a
	// WhatsApp or chat request, os_turn.go). When set, it is validated like an owner's edit
	// and the version starts at script_ready: no script job and no second script charge.
	Script *VideoScript `json:"script,omitempty"`
	// Approach is the ad template the script follows (educate, day-in-the-life, routine,
	// problem-agitate-solve, before-after, myth-fact, founder-story, testimonial, comparison,
	// unboxing-demo; marketflow-ai's library). "" lets marketflow-ai choose from the brief.
	Approach string `json:"approach"`
	// Tactics are the marketing moves the owner chose (marketflow-ai GET /os/tactics keys, at most
	// 4); Remix is the structure and style of a working ad to follow (POST /os/remix), labels only.
	Tactics []string       `json:"tactics,omitempty"`
	Remix   map[string]any `json:"remix,omitempty"`
	// RemixFrom is a resource pool item whose ready style the ad follows (GET .../assets lists
	// them as remixes); used only when Remix is empty, and free of the monthly remix count.
	RemixFrom string `json:"remix_from,omitempty"`
	// OwnerScenes makes real scenes from the owner's photos and clips (camera moves, the product
	// placed in new settings, the clips' best moments) instead of showing them as they are (owner,
	// 2026-12-03). Unset is on; it costs more and falls back to the plain ad when credits are short.
	OwnerScenes *bool `json:"owner_scenes,omitempty"`
	// AutoStoryboard draws the storyboard as soon as the Studio writer's script is ready
	// (metadata.auto_storyboard). A WhatsApp request has no Studio page to press in, so
	// marketflow-ai sets it and the storyboard_ready message follows (os_turn.go).
	AutoStoryboard bool `json:"auto_storyboard,omitempty"`

	// Sound is the transition sounds (a whoosh on each cut, a chime on the end card): "auto"
	// (default) or "off" (drama plan Phase 2). MusicMood is the owner's music mood, written
	// into the script's mood when the script is written; "" lets the writer choose.
	Sound     string `json:"sound,omitempty"`
	MusicMood string `json:"music_mood,omitempty"`

	// Autopilot marks a video an autopilot run makes in veto-window mode (metadata.autopilot,
	// autopilot_hook.go). Only the worker's run sets it; a request body never can.
	Autopilot map[string]any `json:"-"`

	// brandKeys are the tenant's brand image keys, set by CreateVideoAd; validate keeps as many
	// as fit after the offering's photos.
	brandKeys []string
	// picked is set when the owner chose brand pictures in the picker: the offering's photos are
	// then not added back by default.
	picked bool
}

// metaBrandImageKeys holds a video ad's brand image keys. They are photos after photo_urls
// (script assets len(photo_urls)+1 onwards) and are signed only when a job is sent.
const metaBrandImageKeys = "brand_image_keys"

// adPhotoCount is how many photos a video ad's script may use: the offering's and the brand's.
func adPhotoCount(meta map[string]any) int {
	return len(strs(meta["photo_urls"])) + len(strs(meta[metaBrandImageKeys]))
}

func (in *VideoAdInput) validate(brief *ent.CreativeBrief) error {
	if in.Format == "" {
		in.Format = defaultVideoFormat
	}
	if !adFormats[in.Format] {
		return invalid("format must be 1920x1080, 1080x1080, 1080x1350 or 1080x1920")
	}
	if in.Seconds == 0 {
		in.Seconds = 30
	}
	lo, hi := minAdSeconds, maxAdSeconds
	if SeriesOf(brief.Metadata) != nil {
		lo, hi = seriesMinSeconds, seriesMaxSeconds // teaser series ads are 6 to 15 seconds
	}
	if in.Seconds < lo || in.Seconds > hi {
		return invalid(fmt.Sprintf("seconds must be %d to %d", lo, hi))
	}
	if in.Language == "" {
		in.Language = brief.Language
	}
	if !languages[in.Language] {
		return invalid("language must be en or sw")
	}
	if in.Tier == "" {
		in.Tier = "standard"
	}
	if !tiers[in.Tier] {
		return invalid("tier must be standard or premium")
	}
	if !videoKinds[in.Kind] {
		return invalid("kind must be template, presenter or presenter_premium")
	}
	switch in.Sound = strings.ToLower(strings.TrimSpace(in.Sound)); in.Sound {
	case "", SoundAuto, SoundOff:
	default:
		return invalid("sound must be auto or off")
	}
	if in.MusicMood = strings.ToLower(strings.TrimSpace(in.MusicMood)); in.MusicMood != "" && !musicMoods[in.MusicMood] {
		return invalid("music_mood must be one of " + strings.Join(MusicMoods, ", "))
	}
	if in.Kind == "" {
		in.Kind = VideoTemplate
	}
	if in.Kind == VideoPresenterPremium {
		in.Tier = "premium"
	}
	mode, ok := cleanAudioMode(in.AudioMode, in.Script != nil)
	if !ok {
		return invalid("audio_mode must be music or music_voice")
	}
	in.AudioMode = mode
	if len([]rune(in.ActorPrompt)) > 300 {
		return invalid("actor_prompt is up to 300 characters")
	}
	if !adDeliveries[in.Delivery] {
		return invalid("delivery must be ad, ugc, kids, story or info")
	}
	if in.VoiceGender != "" && in.VoiceGender != "female" && in.VoiceGender != "male" {
		return invalid("voice_gender must be female or male")
	}
	if len(in.Voice) > 100 || len(in.VoiceAccent) > 40 {
		return invalid("voice or voice_accent is too long")
	}
	if in.Approach = strings.ToLower(strings.TrimSpace(in.Approach)); !validApproach(in.Approach) {
		return invalid("approach is an ad template key such as myth-fact or day-in-the-life")
	}
	if in.Tactics = cleanTactics(in.Tactics); len(in.Tactics) > maxTactics {
		return invalid("choose at most 4 tactics")
	}
	in.Remix = cleanRemix(in.Remix)
	if len(in.PhotoURLs) == 0 && !in.picked {
		in.PhotoURLs = strs(brief.Offering["photo_urls"])
	}
	if len(in.PhotoURLs) > maxAdPhotos || len(in.FootageURLs) > maxAdFootage {
		return invalid(fmt.Sprintf("at most %d photos and %d clips", maxAdPhotos, maxAdFootage))
	}
	if room := maxAdPhotos - len(in.PhotoURLs); len(in.brandKeys) > room {
		in.brandKeys = in.brandKeys[:room]
	}
	if len(in.PhotoURLs)+len(in.brandKeys)+len(in.FootageURLs) == 0 {
		return invalid("add at least one product photo or clip")
	}
	for _, u := range append(append([]string{}, in.PhotoURLs...), in.FootageURLs...) {
		if !strings.HasPrefix(u, "https://") && !strings.HasPrefix(u, "http://") {
			return invalid("photo_urls and footage_urls must be http(s) links")
		}
	}
	for _, f := range []*string{&in.Headline, &in.Subline, &in.Price, &in.CTA} {
		*f = strings.TrimSpace(*f)
		if len(*f) > maxCopyLen {
			return invalid(fmt.Sprintf("end card text is limited to %d characters per line", maxCopyLen))
		}
	}
	if in.MusicURL = strings.TrimSpace(in.MusicURL); in.MusicURL != "" {
		if !strings.HasPrefix(in.MusicURL, "https://") || len(in.MusicURL) > 1000 {
			return invalid("music_url must be an https link")
		}
		if !in.MusicLicensed {
			return invalid("confirm you have the right to use this music in ads")
		}
	}
	return nil
}

// CreateVideoAd queues a video ad's script step. Rendering is a separate,
// paid step after the owner has seen the script (RenderVideoAd).
func (s *Service) CreateVideoAd(ctx context.Context, tenantID, briefID uuid.UUID, in VideoAdInput) (*ent.CreativeVersion, error) {
	brief, err := s.brief(ctx, tenantID, briefID)
	if err != nil {
		return nil, err
	}
	// Ticked Facebook, Instagram and stock pictures are kept as copies first (asset_keep.go); they
	// are then used like ticked brand pictures.
	// Made without the picker (WhatsApp, the autopilot, a proposal, a series episode): start from what
	// the picker would tick, so the offering's own pictures, the website's real product screens and a
	// matching pool clip are used instead of every brand picture (owner, 2026-12-05).
	if len(in.PhotoURLs) == 0 && len(in.FootageURLs) == 0 && in.Script == nil && s.pickAssets != nil {
		in.PhotoURLs, in.FootageURLs = s.pickAssets(ctx, tenantID, briefID)
	}
	var kept []string
	in.PhotoURLs, kept = s.keepLinkedPictures(ctx, tenantID, brief, in.PhotoURLs)
	if t, err := s.db.Tenant.Get(ctx, tenantID); err == nil {
		in.brandKeys = brandimages.Keys(t.Metadata, tenantID, 0)
		if s.crossShare != nil && s.crossShare(ctx, tenantID) {
			// Google-made pictures join the Studio's pool for the next ads and posts on every platform.
			in.brandKeys = brandimages.KeysWithGoogle(t.Metadata, tenantID, 0)
		}
		// Brand pictures the owner ticked in the picker arrive as short-lived links: they are kept
		// by key, and then only the ticked ones are used, in the order chosen.
		own := map[string]bool{}
		for _, k := range in.brandKeys {
			own[k] = true
		}
		if rest, chosen := splitBrandLinks(in.PhotoURLs, tenantID, own); len(chosen) > 0 {
			in.PhotoURLs, in.brandKeys, in.picked = rest, chosen, true
		}
	}
	if len(kept) > 0 {
		if !in.picked {
			in.brandKeys = nil
		}
		in.brandKeys, in.picked = appendNew(in.brandKeys, kept), true
	}
	series := SeriesOf(brief.Metadata)
	seriesVideoDefaults(&in, series)
	if in.Format == "" {
		in.Format = videoDefaultFormat(ctx, s.db, tenantID)
	}
	if err := in.validate(brief); err != nil {
		return nil, err
	}
	if err := s.checkFaceChoice(ctx, tenantID, in.Kind, in.FaceID); err != nil {
		return nil, err
	}
	// Refused before the script is written: a plan without this kind of video cannot render it.
	if err := s.CheckVideoFeature(ctx, tenantID, VideoFeature(KindVideoAd, in.Kind)); err != nil {
		return nil, err
	}
	// A style from the business's resource pool (resource_pool.go) is a ready preset: it is used
	// when no other remix is given, and it is free of the plan's monthly remix count.
	poolRemix := ""
	if in.Remix == nil && strings.TrimSpace(in.RemixFrom) != "" {
		t, err := s.db.Tenant.Get(ctx, tenantID)
		if err != nil {
			return nil, err
		}
		r, ok := poolRemixByID(ctx, s.db, t, in.RemixFrom)
		if !ok {
			return nil, invalid("that style is not in your resource pool")
		}
		poolRemix = strings.TrimSpace(in.RemixFrom)
		in.Remix = r
	}
	// Tactics and a remix are plan tools; a remix also counts against the month (studio_gate.go).
	studioRemix := in.Remix
	if poolRemix != "" {
		studioRemix = nil
	}
	if err := s.checkStudioInput(ctx, tenantID, in.Tactics, studioRemix); err != nil {
		return nil, err
	}
	// The script itself is paid work: refused at 0 AI credits.
	if err := s.checkCredits(ctx, tenantID); err != nil {
		return nil, err
	}
	if err := s.checkLiveDrafts(ctx, tenantID); err != nil {
		return nil, err
	}
	name := strings.TrimSpace(str(brief.Offering["name"]))
	if name == "" {
		name = brief.Title
	}
	card := map[string]any{"headline": firstNonEmpty(in.Headline, shortHeadline(name)), "subline": in.Subline,
		"price": firstNonEmpty(in.Price, offeringPrice(brief.Offering), s.catalogPrice(ctx, tenantID, brief.Offering)), "cta": in.CTA}
	if series != nil && series.Stage == SeriesClueStage {
		card["price"] = "" // a clue never shows what the product costs
	}
	meta := map[string]any{"stage": StageScript, "seconds": in.Seconds, "language": in.Language,
		"photo_urls": in.PhotoURLs, "footage_urls": in.FootageURLs, "video_kind": in.Kind, metaAudioMode: in.AudioMode}
	for k, v := range map[string]string{"voice": in.Voice, "delivery": in.Delivery, "voice_gender": in.VoiceGender,
		"voice_accent": in.VoiceAccent, "actor_prompt": strings.TrimSpace(in.ActorPrompt), "music_url": in.MusicURL,
		"approach": in.Approach, metaFaceID: in.FaceID, metaSound: in.Sound, metaMusicMood: in.MusicMood} {
		if v != "" {
			meta[k] = v
		}
	}
	if in.MusicURL != "" {
		meta["music_licensed_confirmed"] = true
	}
	if len(in.Tactics) > 0 {
		meta[metaTactics] = in.Tactics
	}
	if in.Remix != nil {
		meta[metaRemix] = in.Remix
	}
	if poolRemix != "" {
		meta[metaRemixSource] = "pool:" + poolRemix
	}
	meta[metaOwnerScenes] = in.OwnerScenes == nil || *in.OwnerScenes
	if len(in.brandKeys) > 0 {
		meta[metaBrandImageKeys] = in.brandKeys
	}
	if fi := footageInfoMeta(describeFootage(ctx, tenantID, in.FootageURLs, s.footageDescribers)); fi != nil {
		meta[metaFootageInfo] = fi
	}
	// Set in the insert itself, so the Renderer's first read of the version already carries it.
	if len(in.Autopilot) > 0 {
		meta[MetaAutopilot] = in.Autopilot
	}
	if in.AutoStoryboard && in.Script == nil {
		meta[metaAutoStoryboard] = true
	}
	if in.Script != nil {
		return s.insertScriptedVideoAd(ctx, tenantID, brief, in, map[string]any{"end_card": card}, meta)
	}
	return s.insertVersion(ctx, tenantID, briefID, nil, KindVideoAd, in.Tier, in.Format, map[string]any{"end_card": card}, meta)
}

// ScriptInput is the owner's edit of a video ad's script and end card. Nil
// fields keep what is there.
type ScriptInput struct {
	Script  *VideoScript   `json:"script"`
	EndCard map[string]any `json:"end_card"`
	// Sound is the Sound panel's transition sounds and Foley choices (sound.go).
	Sound *SoundChoice `json:"sound,omitempty"`
}

// VideoScript is marketflow-ai's video_script contract as the studio stores it.
type VideoScript struct {
	Format string        `json:"format"`
	Hooks  []string      `json:"hooks"`
	Scenes []ScriptScene `json:"scenes"`
	CTA    string        `json:"cta"`
	// Mood is a few words on how the background music should feel; it goes to the render.
	Mood string `json:"mood,omitempty"`
	// Approach is the ad template the script follows; Actor describes the on-screen presenter
	// in one line, used for the storyboard's actor when the owner gave no description.
	Approach string `json:"approach,omitempty"`
	Actor    string `json:"actor,omitempty"`
}

// ScriptScene is one scene of a script.
type ScriptScene struct {
	ID        string  `json:"id"`
	DurationS float64 `json:"duration_s"`
	Shot      string  `json:"shot"`
	Asset     int     `json:"asset,omitempty"`
	Visual    string  `json:"visual"`
	// Setting is where the scene happens, from the setting brief (marketflow-ai team/setting_brief.go).
	Setting   string `json:"setting,omitempty"`
	Voiceover string `json:"voiceover"`
	Caption   string `json:"caption"`
	// SFX is an optional short sound cue played at the scene's start (marketflow-ai renders it).
	SFX string `json:"sfx,omitempty"`
	// Speaker is who reads the line in a two-voice UGC ad: "male", "female" or "" (one voice).
	// marketflow-ai reads two voices only for the ugc delivery.
	Speaker string `json:"speaker,omitempty"`
	// StartS is where an owner_footage scene starts inside its clip, in seconds (footage_info.go);
	// 0 lets marketflow-ai pick the moment.
	StartS float64 `json:"start_s,omitempty"`
	// Move is the camera move of a scene made from the owner's photo ("slow orbit"), written by
	// marketflow-ai's script writer when the ad makes scenes from the owner's media.
	Move string `json:"move,omitempty"`
}

// maxSceneMove is marketflow-ai's camera move cap.
const maxSceneMove = 80

// Script sound, approach and actor limits, the same as marketflow-ai's.
const (
	maxSceneSFX    = 60
	maxScriptMood  = 120
	maxApproach    = 40
	maxScriptActor = 300
	// maxSceneSetting is marketflow-ai's setting line cap.
	maxSceneSetting = 240
)

// scriptSpeakers are the speakers a scene may have.
var scriptSpeakers = map[string]bool{"": true, "male": true, "female": true}

// validApproach reports an empty approach or a template key: lowercase letters and hyphens.
func validApproach(a string) bool {
	if len(a) > maxApproach {
		return false
	}
	for _, r := range a {
		if !(r >= 'a' && r <= 'z') && r != '-' {
			return false
		}
	}
	return true
}

// validate checks a script; in a music-only ad (musicOnly) the narrator's lines may all be empty,
// since the captions carry the message.
func (v *VideoScript) validate(photos, footage int, kind string, musicOnly bool) error {
	if len(v.Scenes) < 2 || len(v.Scenes) > maxAdScenes {
		return invalid(fmt.Sprintf("a script has 2 to %d scenes", maxAdScenes))
	}
	if v.Mood = strings.TrimSpace(v.Mood); utf8.RuneCountInString(v.Mood) > maxScriptMood {
		return invalid(fmt.Sprintf("the music mood is up to %d characters", maxScriptMood))
	}
	if v.Approach = strings.ToLower(strings.TrimSpace(v.Approach)); !validApproach(v.Approach) {
		return invalid("the script's approach is an ad template key such as myth-fact")
	}
	if v.Actor = strings.TrimSpace(v.Actor); utf8.RuneCountInString(v.Actor) > maxScriptActor {
		return invalid(fmt.Sprintf("the actor description is up to %d characters", maxScriptActor))
	}
	chars := 0
	for i := range v.Scenes {
		sc := &v.Scenes[i]
		sc.Voiceover, sc.Caption = strings.TrimSpace(sc.Voiceover), strings.TrimSpace(sc.Caption)
		sc.Visual = strings.TrimSpace(sc.Visual)
		if sc.Setting = strings.TrimSpace(sc.Setting); utf8.RuneCountInString(sc.Setting) > maxSceneSetting {
			return invalid(fmt.Sprintf("scene %d: the setting is up to %d characters", i+1, maxSceneSetting))
		}
		if sc.Speaker = strings.ToLower(strings.TrimSpace(sc.Speaker)); !scriptSpeakers[sc.Speaker] {
			return invalid(fmt.Sprintf("scene %d: the speaker is male, female or empty", i+1))
		}
		if sc.SFX = strings.TrimSpace(sc.SFX); utf8.RuneCountInString(sc.SFX) > maxSceneSFX {
			return invalid(fmt.Sprintf("scene %d: the sound cue is up to %d characters", i+1, maxSceneSFX))
		}
		if sc.Shot == "presenter" {
			if !isPresenter(kind) {
				return invalid(fmt.Sprintf("scene %d: a presenter scene needs the presenter video type", i+1))
			}
			if sc.Voiceover == "" || utf8.RuneCountInString(sc.Voiceover) > maxPresenterVoice {
				return invalid(fmt.Sprintf("scene %d: a presenter scene says 1 to %d characters", i+1, maxPresenterVoice))
			}
			if utf8.RuneCountInString(sc.Visual) > maxSceneVisual {
				return invalid(fmt.Sprintf("scene %d: the visual is up to %d characters", i+1, maxSceneVisual))
			}
			if sc.ID == "" {
				sc.ID = fmt.Sprintf("s%d", i+1)
			}
			chars += utf8.RuneCountInString(sc.Voiceover)
			continue
		}
		if !adShots[sc.Shot] {
			return invalid(fmt.Sprintf("scene %d: shot must be presenter, product_clip, product_scene, b_roll, owner_footage or end_card", i+1))
		}
		if utf8.RuneCountInString(sc.Visual) > maxSceneVisual {
			return invalid(fmt.Sprintf("scene %d: the visual is up to %d characters", i+1, maxSceneVisual))
		}
		limit := photos
		if sc.Shot == "owner_footage" {
			limit = footage
		}
		if sc.Asset < 0 || sc.Asset > limit || (sc.Shot == "owner_footage" && footage == 0) || (sc.Shot != "owner_footage" && photos == 0) {
			return invalid(fmt.Sprintf("scene %d uses a photo or clip this ad does not have", i+1))
		}
		cleanStartS(sc, nil)
		if utf8.RuneCountInString(sc.Voiceover) > maxSceneVoice || utf8.RuneCountInString(sc.Caption) > maxSceneCaption {
			return invalid(fmt.Sprintf("scene %d: voiceover up to %d characters, caption up to %d", i+1, maxSceneVoice, maxSceneCaption))
		}
		if utf8.RuneCountInString(sc.Move) > maxSceneMove {
			return invalid(fmt.Sprintf("scene %d: the camera move is up to %d characters", i+1, maxSceneMove))
		}
		if sc.ID == "" {
			sc.ID = fmt.Sprintf("s%d", i+1)
		}
		chars += utf8.RuneCountInString(sc.Voiceover)
	}
	if (chars == 0 && !musicOnly) || chars > maxAdVoiceChars {
		return invalid(fmt.Sprintf("the voice-over is 1 to %d characters in all (about 60 seconds)", maxAdVoiceChars))
	}
	return nil
}

// UpdateScript stores the owner's edits of a script waiting for review. The
// restricted-category flags are worked out again over the new words;
// marketflow-ai checks compliance once more before it renders.
func (s *Service) UpdateScript(ctx context.Context, tenantID, id uuid.UUID, in ScriptInput) (*ent.CreativeVersion, error) {
	v, err := s.version(ctx, tenantID, id)
	if err != nil {
		return nil, err
	}
	if v.Kind != KindVideoAd || v.Status != StatusScriptReady {
		return nil, fmt.Errorf("%w: only a video ad script waiting for review can be edited", ErrConflict)
	}
	copyFields := copyMap(v.Copy)
	if in.Script != nil {
		if err := in.Script.validate(adPhotoCount(v.Metadata), len(strs(v.Metadata["footage_urls"])), videoKind(v), audioModeOf(v.Metadata) == AudioModeMusic); err != nil {
			return nil, err
		}
		copyFields["script"] = toMap(in.Script)
	}
	if in.EndCard != nil {
		card := map[string]any{}
		for _, k := range []string{"headline", "subline", "price", "cta"} {
			t := strings.TrimSpace(str(in.EndCard[k]))
			if len(t) > maxCopyLen {
				return nil, invalid(fmt.Sprintf("end card text is limited to %d characters per line", maxCopyLen))
			}
			card[k] = t
		}
		copyFields["end_card"] = card
	}
	meta := copyMap(v.Metadata)
	if err := in.Sound.apply(meta); err != nil {
		return nil, err
	}
	if in.Script != nil || in.EndCard != nil {
		meta["script_edited_at"] = s.nowFn().UTC().Format(time.RFC3339)
		// Changed words or scenes make a new generation plan, approved again before the render.
		// A sound choice alone does not: the plan's prompts and frames stay as they were.
		delete(meta, metaGenerationPlan)
	}
	// New words or scenes need a fresh look at the storyboard before a presenter render.
	if sb, ok := meta["storyboard"].(map[string]any); ok && in.Script != nil {
		sb = copyMap(sb)
		for _, k := range []string{"approved_at", "approved_by", "approved_by_kind", "approved_by_agent"} {
			delete(sb, k)
		}
		meta["storyboard"] = sb
	}
	if cats := restrictedCategories(scriptText(copyFields)...); len(cats) > 0 {
		meta["restricted_categories"] = cats
	} else {
		delete(meta, "restricted_categories")
	}
	n, err := s.db.CreativeVersion.Update().
		Where(creativeversion.ID(id), creativeversion.TenantID(tenantID), creativeversion.StatusEQ(StatusScriptReady)).
		SetCopy(copyFields).SetMetadata(meta).
		Save(ctx)
	if err != nil {
		return nil, err
	}
	if n == 0 {
		return nil, fmt.Errorf("%w: the script is no longer waiting for review", ErrConflict)
	}
	return s.version(ctx, tenantID, id)
}

// RenderVideoAd queues the paid render of a reviewed script. It counts toward
// the daily render cap.
func (s *Service) RenderVideoAd(ctx context.Context, tenantID, id uuid.UUID) (*ent.CreativeVersion, error) {
	v, err := s.version(ctx, tenantID, id)
	if err != nil {
		return nil, err
	}
	// A render that failed (a lost job, a provider outage) can be tried again as it is: its script,
	// storyboard and plan approvals are unchanged (owner, 2026-11-24: a failed card had no retry).
	retry := v.Status == StatusFailed && stage(v) == StageRender
	if v.Kind != KindVideoAd || (v.Status != StatusScriptReady && !retry) {
		return nil, fmt.Errorf("%w: only a video ad script waiting for review, or a failed render, can be rendered", ErrConflict)
	}
	if _, ok := v.Copy["script"]; !ok {
		return nil, fmt.Errorf("%w: this video ad has no script", ErrConflict)
	}
	// Checked again at render time: the plan may have changed since the script was written.
	if err := s.CheckVideoFeature(ctx, tenantID, VideoFeature(KindVideoAd, videoKind(v))); err != nil {
		return nil, err
	}
	if isPresenter(videoKind(v)) && !storyboardApproved(v) {
		return nil, fmt.Errorf("%w: approve the storyboard before rendering a presenter ad", ErrConflict)
	}
	if err := checkFace(ctx, s.db, v, s.nowFn); err != nil {
		return nil, err
	}
	// The owner approves the exact prompts and first frames before anything is paid for.
	if err := checkPlanForRender(v); err != nil {
		return nil, err
	}
	meta := copyMap(v.Metadata)
	// A pharmacy's medicine ad is not rendered before its PPB approval reference is entered; with
	// one, the reference goes on the end card (ppb_approval.go). Checked before the daily cap is taken.
	ppbCopy, err := s.ppbForRender(ctx, tenantID, v, meta)
	if err != nil {
		return nil, err
	}
	if err := s.checkDailyCap(ctx, tenantID); err != nil {
		return nil, err
	}
	meta["stage"] = StageRender
	delete(meta, "attempts") // the render's attempts count from zero
	// The render's deadline counts from its own start. The storyboard's job_started_at was kept
	// before 2026-11-19, so a render queued more than jobDeadline after its storyboard failed as
	// "took too long" within minutes, although every clip finished and its webhook arrived.
	delete(meta, "job_started_at")
	delete(meta, "polled_at")
	upd := s.db.CreativeVersion.Update().
		Where(creativeversion.ID(id), creativeversion.TenantID(tenantID), creativeversion.StatusEQ(v.Status)).
		SetStatus(StatusQueued).SetMetadata(meta).ClearError()
	if ppbCopy != nil {
		upd.SetCopy(ppbCopy)
	}
	n, err := upd.Save(ctx)
	if err != nil {
		return nil, err
	}
	if n == 0 {
		return nil, fmt.Errorf("%w: the script is no longer waiting for review", ErrConflict)
	}
	return s.version(ctx, tenantID, id)
}

// RetryVideoAd tries a failed video ad again on the same version, from the step that failed
// (owner, 2026-12-03: a failed script had no retry, and one Try again on the failed card serves
// every step). A failed render goes through RenderVideoAd unchanged; a failed script is written
// again with the same inputs, after the same credit and live-draft checks as the first press.
func (s *Service) RetryVideoAd(ctx context.Context, tenantID, id uuid.UUID) (*ent.CreativeVersion, error) {
	v, err := s.version(ctx, tenantID, id)
	if err != nil {
		return nil, err
	}
	if v.Kind != KindVideoAd || v.Status != StatusFailed {
		return nil, fmt.Errorf("%w: only a failed video ad can be tried again", ErrConflict)
	}
	if stage(v) == StageRender {
		return s.RenderVideoAd(ctx, tenantID, id)
	}
	if err := s.checkCredits(ctx, tenantID); err != nil {
		return nil, err
	}
	meta := copyMap(v.Metadata)
	meta["stage"] = StageScript
	// A storyboard that could not start (the words check, too few credits, marketflow-ai busy) is
	// started again from the same script: the script and the owner's storyboard choices are kept,
	// and nothing is written or paid for twice.
	if stage(v) == StageStoryboard {
		if _, ok := v.Copy["script"]; ok {
			if err := s.CheckVideoFeature(ctx, tenantID, VideoFeature(KindVideoAd, videoKind(v))); err != nil {
				return nil, err
			}
			meta["stage"] = StageStoryboard
			delete(meta, "storyboard_error")
		}
	}
	delete(meta, "attempts")
	delete(meta, "job_started_at")
	delete(meta, "polled_at")
	n, err := s.db.CreativeVersion.Update().
		Where(creativeversion.ID(id), creativeversion.TenantID(tenantID), creativeversion.StatusEQ(StatusFailed)).
		SetStatus(StatusQueued).SetMetadata(meta).ClearError().
		Save(ctx)
	if err != nil {
		return nil, err
	}
	if n == 0 {
		return nil, fmt.Errorf("%w: this video ad is no longer failed", ErrConflict)
	}
	return s.version(ctx, tenantID, id)
}

// scriptCall is marketflow-ai's POST /api/v1/internal/creative/script body.
type scriptCall struct {
	TenantID  string `json:"tenant_id"`
	VersionID string `json:"version_id"`
	// Attempt is this version's script attempt: marketflow-ai charges a later attempt under its
	// own key, so a script written again after a refunded failure is paid for.
	Attempt int `json:"attempt,omitempty"`
	// OwnerScenes asks the writer to plan real scenes around the owner's photos and clips.
	OwnerScenes bool `json:"owner_scenes,omitempty"`
	// AudioMode is music (no narrator: the writer makes the captions the message) or music_voice.
	AudioMode string `json:"audio_mode"`
	Offering  string `json:"offering"`
	Facts     string `json:"facts"`
	Objective string `json:"objective"`
	Audience  string `json:"audience"`
	// People is the brand market's people, so every actor and scene person is cast from it (cast_look.go).
	People   string `json:"people,omitempty"`
	Language string `json:"language"`
	Seconds  int    `json:"seconds"`
	Photos   int    `json:"photos"`
	Footage  int    `json:"footage"`
	Kind     string `json:"kind"`
	Charge   bool   `json:"charge"`
	// Format is the ad's format, so the writer knows its shape.
	Format string `json:"format,omitempty"`
	// BrandPhotos is how many of the photos (the last ones) are pictures of the business itself
	// (shop, team, products in use) rather than of the offering.
	BrandPhotos int `json:"brand_photos,omitempty"`
	// ActorNameStyle and ActorNames are the owner's naming choice for on-screen actors (brand
	// context). With names, the writer uses only those; with a style only, names of that style.
	ActorNameStyle string   `json:"actor_name_style,omitempty"`
	ActorNames     []string `json:"actor_names,omitempty"`
	// Delivery is the owner's voice delivery: "ugc" makes a creator-style script, which may be
	// written for two voices taking turns. Approach is the asked-for ad template, if any.
	Delivery string `json:"delivery,omitempty"`
	Approach string `json:"approach,omitempty"`
	// Reviews are the business's published reviews ("quote | who said it"), the only ones the
	// testimonial template may quote (owner, 2026-11-14: any review already on the public page).
	Reviews []string `json:"reviews,omitempty"`
	// PresenterSpeaker is the gender of the actor already saved on the brief: presenter lines
	// follow it, so the voice matches the face (owner, 2026-11-14).
	PresenterSpeaker string `json:"presenter_speaker,omitempty"`
	// Place is where the business is and how it looks, for the setting brief (place.go).
	Place *placeFacts `json:"place,omitempty"`
	// ActorPrompt is the presenter the owner described (the brief's actor when kept), for the writer.
	ActorPrompt string `json:"actor_prompt,omitempty"`
	// Series is the ad's place in a teaser series (teaser_series.go); a clue never names the offering.
	Series map[string]any `json:"series,omitempty"`
	// Tactics and Remix are the owner's chosen moves and a working ad's style (tactics.go).
	Tactics []string       `json:"tactics,omitempty"`
	Remix   map[string]any `json:"remix,omitempty"`
	// FootageInfo describes the clips (and the moments inside them) when a source knows them, so
	// the writer can put a real place or moment on the beat the voice-over names it (footage_info.go).
	FootageInfo []FootageInfo `json:"footage_info,omitempty"`
}

// maxScriptReviews is the most published reviews sent with one script call.
const maxScriptReviews = 5

// publishedReviews returns the tenant's published reviews for the script writer, best rated and
// in display order first. A read failure sends none: the testimonial template is then not used.
func (r *Renderer) publishedReviews(ctx context.Context, tenantID uuid.UUID) []string {
	rows, err := r.db.Testimonial.Query().
		Where(testimonial.TenantID(tenantID), testimonial.IsPublished(true)).
		Order(ent.Asc(testimonial.FieldDisplayOrder)).
		Limit(50).All(ctx)
	if err != nil {
		r.logger.Warn("published reviews not read for the script", zap.String("tenant", tenantID.String()), zap.Error(err))
		return nil
	}
	rankReviews(rows)
	out := make([]string, 0, maxScriptReviews)
	for _, t := range rows {
		if line := reviewLine(t); line != "" {
			out = append(out, line)
		}
		if len(out) == maxScriptReviews {
			break
		}
	}
	return out
}

// briefActorGender is the gender of the actor saved on a brief: the recorded one, else read
// from its description ("" when it says neither).
func briefActorGender(meta map[string]any) string {
	actor, ok := meta["actor"].(map[string]any)
	if !ok || str(actor["url"]) == "" {
		return ""
	}
	switch g := strings.ToLower(str(actor["gender"])); g {
	case "male", "female":
		return g
	}
	words := " " + strings.Join(strings.FieldsFunc(strings.ToLower(str(actor["prompt"])), func(c rune) bool {
		return c < 'a' || c > 'z'
	}), " ") + " "
	has := func(list ...string) bool {
		for _, w := range list {
			if strings.Contains(words, " "+w+" ") {
				return true
			}
		}
		return false
	}
	m := has("man", "male", "guy", "boy", "father", "dad", "gentleman", "mwanamume", "kijana", "he", "his", "him")
	f := has("woman", "female", "lady", "girl", "mother", "mum", "mom", "mwanamke", "she", "her")
	switch {
	case m && !f:
		return "male"
	case f && !m:
		return "female"
	}
	return ""
}

// writeScript runs a claimed video ad's script step: marketflow-ai writes and
// reviews the script synchronously, and the version waits for the owner.
func (r *Renderer) writeScript(ctx context.Context, v *ent.CreativeVersion) {
	meta := copyMap(v.Metadata)
	meta["attempts"] = intOf(meta["attempts"]) + 1
	_, _ = r.db.CreativeVersion.UpdateOneID(v.ID).SetMetadata(meta).Save(ctx)

	b, err := r.db.CreativeBrief.Query().Where(creativebrief.ID(v.BriefID)).Only(ctx)
	if err != nil {
		r.failJob(ctx, v.ID, err)
		return
	}
	name := strings.TrimSpace(str(b.Offering["name"]))
	if name == "" {
		name = b.Title
	}
	call := scriptCall{TenantID: v.TenantID.String(), VersionID: v.ID.String(), Offering: excerpt(name, 300),
		Facts: withOwnerRequest(offeringFacts(b.Offering), b.Metadata), Objective: b.Objective, Audience: b.Audience, Language: str(meta["language"]),
		Seconds: intOf(meta["seconds"]), Photos: adPhotoCount(meta), Footage: len(strs(meta["footage_urls"])),
		Kind: videoKind(v), Charge: true, BrandPhotos: len(strs(meta[metaBrandImageKeys])), Format: v.Format,
		Delivery: str(meta["delivery"]), Approach: str(meta["approach"]),
		PresenterSpeaker: briefActorGender(b.Metadata), Reviews: r.publishedReviews(ctx, v.TenantID)}
	call.People = castLookFor(ctx, r.db, v.TenantID)
	call.Attempt = intOf(meta["attempts"])
	call.Series = seriesScript(SeriesOf(b.Metadata))
	call.Tactics, call.Remix = tacticsOf(meta, b.Metadata), remixOf(meta, b.Metadata)
	call.FootageInfo = footageInfoOf(meta)
	call.OwnerScenes = ownerScenes(v)
	call.AudioMode = audioModeOf(meta)
	call.ActorPrompt = excerpt(str(meta["actor_prompt"]), 300)
	if call.ActorPrompt == "" {
		if actor, ok := b.Metadata["actor"].(map[string]any); ok {
			call.ActorPrompt = excerpt(str(actor["prompt"]), 300)
		}
	}
	if t, err := r.db.Tenant.Get(ctx, v.TenantID); err == nil {
		call.ActorNameStyle, call.ActorNames = marketingos.ActorNaming(t.Metadata)
	}
	if p := r.resolvePlace(ctx, v.TenantID, b.Offering, true); p.Facts.Address != "" || len(p.Facts.Pages) > 0 || len(p.Facts.Pictures) > 0 {
		call.Place = &p.Facts
	}
	data, status, err := r.aiCall(ctx, http.MethodPost, "/api/v1/internal/creative/script", call, scriptCallTimeout)
	if err == nil && status != http.StatusOK {
		err = aiStatusError(status, data)
		if status == http.StatusUnprocessableEntity {
			// The review blocked the script: keep its findings for the owner.
			var blocked struct {
				Findings []map[string]any `json:"findings"`
			}
			if json.Unmarshal(data, &blocked) == nil && len(blocked.Findings) > 0 {
				meta["findings"] = blocked.Findings
				_, _ = r.db.CreativeVersion.UpdateOneID(v.ID).SetMetadata(meta).Save(ctx)
			}
		}
	}
	var reply struct {
		Script         *VideoScript     `json:"script"`
		SettingBrief   map[string]any   `json:"setting_brief"`
		Findings       []map[string]any `json:"findings"`
		HookScores     []HookScore      `json:"hook_scores"`
		CreditsCharged int              `json:"credits_charged"`
		CostUSD        float64          `json:"cost_usd"`
	}
	// The strategy travels inside the script but is not part of its words.
	var plan struct {
		Script struct {
			Strategy map[string]any `json:"strategy"`
		} `json:"script"`
	}
	if err == nil {
		if jerr := json.Unmarshal(data, &reply); jerr != nil || reply.Script == nil || len(reply.Script.Scenes) == 0 {
			err = errors.New("marketflow-ai sent an unreadable script")
		} else {
			_ = json.Unmarshal(data, &plan) // a strategy of another shape is left out
		}
	}
	if err != nil {
		r.failJob(ctx, v.ID, err)
		return
	}
	// The music mood picked on the new ad form becomes the script's mood, so the script's own
	// mood picker shows it and a later change there wins.
	if m := str(meta[metaMusicMood]); m != "" {
		reply.Script.Mood = m
	}
	copyFields := copyMap(v.Copy)
	copyFields["script"] = toMap(reply.Script)
	meta["script_cost_usd"] = reply.CostUSD
	keepStrategy(meta, plan.Script.Strategy)
	if len(reply.SettingBrief) > 0 {
		// Where the scenes happen, as the Strategist wrote it; the Studio shows it with the plan.
		meta[metaSettingBrief] = reply.SettingBrief
	}
	if len(reply.Findings) > 0 {
		meta["findings"] = reply.Findings
	}
	// The hooks' scores (marketflow-ai hook_score.go) show on the Studio's script review; a script
	// written again without them drops the old ones.
	if hs := hookScoresMeta(reply.HookScores); len(hs) > 0 {
		meta[metaHookScores] = hs
	} else {
		delete(meta, metaHookScores)
	}
	if cats := restrictedCategories(append(scriptText(copyFields), b.Title, name)...); len(cats) > 0 {
		meta["restricted_categories"] = cats
	}
	if err := r.db.CreativeVersion.Update().
		Where(creativeversion.ID(v.ID), creativeversion.StatusEQ(StatusRendering)).
		SetStatus(StatusScriptReady).SetCopy(copyFields).SetMetadata(meta).
		SetCredits(v.Credits + reply.CreditsCharged).ClearError().
		Exec(ctx); err != nil {
		r.logger.Error("script written but not recorded", zap.String("version_id", v.ID.String()), zap.Error(err))
		return
	}
	r.logger.Info("video ad script ready", zap.String("version_id", v.ID.String()))
	if meta[metaAutoStoryboard] == true {
		// A WhatsApp request carries on to its storyboard; storyboard_ready tells the requester.
		delete(meta, metaAutoStoryboard)
		if err := queueStoryboard(ctx, r.db, v.TenantID, v.ID, meta, false, false); err != nil {
			r.logger.Warn("auto storyboard not started", zap.String("version_id", v.ID.String()), zap.Error(err))
			r.notifyOSTurn(ctx, v, OSTurnRenderFailed, nil, "The script is ready, but the storyboard could not start. Open the Studio to draw it.")
		}
		return
	}
	// An autopilot video in veto-window mode carries on to its storyboard.
	r.notifyAutopilot(ctx, v, AutopilotScriptReady)
}

// metaAutoStoryboard marks a video ad whose storyboard starts when its script is ready.
const metaAutoStoryboard = "auto_storyboard"

// adCall is marketflow-ai's POST /api/v1/internal/creative/ad body.
type adCall struct {
	// EpisodeCapUSD is a story episode's provider-cost cap; marketflow-ai keeps the lower of it and
	// the platform's per-video ceiling (0: none).
	EpisodeCapUSD float64 `json:"episode_cap_usd,omitempty"`
	// BudgetUSD is the owner's raised budget for this video (metadata.budget_usd, budget.go); above
	// the per-video ceiling it lets the ad keep full quality.
	BudgetUSD float64 `json:"budget_usd,omitempty"`
	TenantID  string  `json:"tenant_id"`
	VersionID string  `json:"version_id"`
	// Enhance makes real scenes from the owner's photos and clips (marketflow-ai owner_media.go).
	Enhance     bool          `json:"enhance,omitempty"`
	Format      string        `json:"format"`
	Tier        string        `json:"tier"`
	Voice       string        `json:"voice,omitempty"`
	Delivery    string        `json:"delivery,omitempty"`
	VoiceGender string        `json:"voice_gender,omitempty"`
	VoiceAccent string        `json:"voice_accent,omitempty"`
	Language    string        `json:"language"`
	Scenes      []ScriptScene `json:"scenes"`
	PhotoURLs   []string      `json:"photo_urls"`
	PhotoInfo   []photoInfo   `json:"photo_info,omitempty"`
	FootageURLs []string      `json:"footage_urls,omitempty"`
	FootageInfo []FootageInfo `json:"footage_info,omitempty"`
	Accent      string        `json:"accent,omitempty"`
	LogoURL     string        `json:"logo_url,omitempty"`
	// LogoURLs are the fallback logos tried in order when logo_url cannot be read (audio_mode.go).
	LogoURLs []string `json:"logo_urls,omitempty"`
	// AudioMode is music or music_voice; always sent (a version without one is music_voice).
	AudioMode string `json:"audio_mode"`
	MusicURL  string `json:"music_url,omitempty"`
	Headline  string `json:"headline,omitempty"`
	Subline   string `json:"subline,omitempty"`
	Price     string `json:"price,omitempty"`
	CTA       string `json:"cta,omitempty"`
	Charge    bool   `json:"charge"`
	// Presenter ads: the approved storyboard's actor and stills, and the scene cache of
	// the version this one revises.
	Kind       string            `json:"kind,omitempty"`
	ActorURL   string            `json:"actor_url,omitempty"`
	Seed       int64             `json:"seed,omitempty"`
	Stills     map[string]string `json:"stills,omitempty"`
	SceneCache []any             `json:"scene_cache,omitempty"`
	// MusicCache is the earlier version's generated music, reused for the same mood (WP1).
	MusicCache map[string]any `json:"music_cache,omitempty"`
	// Mood is the script's music mood, for the generated score (seeded from the new ad form's choice).
	Mood string `json:"mood,omitempty"`
	// TransitionSounds "off" leaves out the whoosh on cuts and the end card chime; "" is auto.
	TransitionSounds string `json:"transition_sounds,omitempty"`
	// Foley "off" makes no sound from the clips' picture (sound.go); "" is auto.
	Foley string `json:"foley,omitempty"`
	// AILabel is the tenant's AI label choice (AILabelKey): false leaves out the on-screen
	// "AI-generated" note on presenter ads. Always sent; marketflow-ai treats a missing value as on.
	AILabel bool `json:"ai_label"`
	// Contacts are the real ways to reach the business, drawn with icons on the end card; Brand and
	// Place tell the self-review whose ad it is and where the business is (place.go).
	Contacts []contact `json:"contacts,omitempty"`
	Brand    string    `json:"brand,omitempty"`
	Place    string    `json:"place,omitempty"`
	// BrandSay is how the brand is said aloud (brand_say.go), for the Seed Audio voice prompt.
	BrandSay string `json:"brand_say,omitempty"`
	// People is the brand market's people (cast_look.go).
	People string `json:"people,omitempty"`
	// LogoPlate is how the logo is backed; LogoEveryScene lays it small over every scene
	// (logo_plate.go). Always sent; marketflow-ai treats a missing value as on.
	LogoPlate      logoPlate `json:"logo_plate"`
	LogoEveryScene bool      `json:"logo_every_scene"`
	// VideoIntro opens the ad with the brand and theme (creative.video_intro); always sent.
	VideoIntro bool `json:"video_intro"`
	// Encode is service_config media.encode (svcconfig.MediaEncode); omitted when unset.
	Encode map[string]any `json:"encode,omitempty"`
	// SafeZone is service_config media.safe_zone (svcconfig.MediaSafeZone): the margins of a
	// vertical video kept clear of words; omitted when unset (Meta's Reels safe zone).
	SafeZone map[string]any `json:"safe_zone,omitempty"`
	// PlainStills are the stills without the in-scene logo, by scene id: a clip whose logo smears
	// is made again from these (marketflow-ai media/branding.go).
	PlainStills map[string]string `json:"plain_stills,omitempty"`
	// StaticScenes carry the tenant's own screenshot and are shown as stills (screens.go).
	StaticScenes []string `json:"static_scenes,omitempty"`
	// CueWords is the short writing a still carries, by scene, and LocalCues the rules (cues.go).
	CueWords  map[string]string `json:"cue_words,omitempty"`
	LocalCues *localCues        `json:"local_cues,omitempty"`
	// Palette and Audience name the brand colours and who the offering is for in the clip prompts
	// (decisions log 164).
	Palette  []string `json:"palette,omitempty"`
	Audience string   `json:"audience,omitempty"`
	// OfferingFacts is the brief's offering (offering_facts.go), for the words check.
	OfferingFacts string `json:"offering_facts,omitempty"`
}

// startAd starts a claimed video ad's render job in marketflow-ai.
func (r *Renderer) startAd(ctx context.Context, v *ent.CreativeVersion) {
	meta := copyMap(v.Metadata)
	var script VideoScript
	if b, err := json.Marshal(v.Copy["script"]); err != nil || json.Unmarshal(b, &script) != nil || len(script.Scenes) == 0 {
		r.failJob(ctx, v.ID, &aiError{msg: "this video ad has no script; write it again"})
		return
	}
	// Checked again at the last moment: the consent may have ended while the render was queued.
	if err := checkFace(ctx, r.db, v, r.nowFn); err != nil {
		r.failJob(ctx, v.ID, &aiError{msg: err.Error()})
		return
	}
	call := r.adCallFor(ctx, v, script, true)
	r.startJob(ctx, v, meta, "/api/v1/internal/creative/ad", call)
}

// adCallFor builds marketflow-ai's ad body for a version (the render, or its quote).
func (r *Renderer) adCallFor(ctx context.Context, v *ent.CreativeVersion, script VideoScript, charge bool) adCall {
	meta := v.Metadata
	card, _ := v.Copy["end_card"].(map[string]any)
	photos, info := r.adPhotos(ctx, v)
	call := adCall{TenantID: v.TenantID.String(), VersionID: v.ID.String(), Format: v.Format, Tier: v.Tier,
		Voice: str(meta["voice"]), Delivery: str(meta["delivery"]), VoiceGender: str(meta["voice_gender"]),
		VoiceAccent: str(meta["voice_accent"]), Language: str(meta["language"]), Scenes: script.Scenes,
		PhotoURLs: photos, PhotoInfo: info, FootageURLs: strs(meta["footage_urls"]), FootageInfo: footageInfoOf(meta),
		Headline: str(card["headline"]), Subline: str(card["subline"]), Price: str(card["price"]), CTA: str(card["cta"]),
		Charge: charge, Kind: videoKind(v), MusicURL: str(meta["music_url"]), Mood: script.Mood,
		AILabel: TenantAILabelText(ctx, r.db, v.TenantID)}
	if str(meta[metaSound]) == SoundOff {
		call.TransitionSounds = SoundOff
	}
	if str(meta[metaFoley]) == SoundOff {
		call.Foley = SoundOff
	}
	call.CueWords, call.LocalCues = cueWords(v), localCuesFor(ctx, r.db, v.TenantID)
	call.People = castLookFor(ctx, r.db, v.TenantID)
	call.BrandSay = brandSayFor(ctx, r.db, v.TenantID)
	call.BudgetUSD = floatOf(meta[metaBudgetUSD])
	call.Enhance = ownerScenes(v)
	b, berr := r.db.CreativeBrief.Query().Where(creativebrief.ID(v.BriefID)).Only(ctx)
	if berr == nil {
		brand, _ := b.Metadata["brand"].(map[string]any)
		call.Accent = str(brand["accent"])
		call.Palette, call.Audience = strs(brand["palette"]), excerpt(strings.TrimSpace(b.Audience), 160)
		call.OfferingFacts = briefFacts(b)
		if s := SeriesOf(b.Metadata); s != nil && s.Kind == SeriesKindStory {
			// A story episode is held to its own cost cap (story.max_episode_usd, default USD 4).
			call.EpisodeCapUSD = storyEpisodeCap(ctx, r.db, v.TenantID)
		}
	} else {
		b = nil
	}
	var offering map[string]any
	if b != nil {
		offering = b.Offering
	}
	place := r.resolvePlace(ctx, v.TenantID, offering, false)
	call.Contacts, call.Brand, call.Place = r.cardContacts(ctx, v, place), place.Brand, place.Line()
	call.LogoURL = brandLogo(ctx, r.db, v.TenantID, b)
	call.LogoURLs = brandLogoFallbacks(ctx, r.db, v.TenantID, call.LogoURL, b)
	call.AudioMode = audioModeOf(meta)
	call.LogoPlate, call.LogoEveryScene = logoPlateFor(ctx, r.db, v.TenantID, b), logoEveryScene(ctx, r.db, v.TenantID)
	call.VideoIntro = videoIntro(ctx, r.db, v.TenantID)
	call.Encode = svcconfig.MediaEncode(ctx, r.db, v.TenantID)
	call.SafeZone = svcconfig.MediaSafeZone(ctx, r.db, v.TenantID)
	// Every kind sends its generated stills: a scene with no matching picture starts from one
	// (frames.go in marketflow-ai), a template ad's included.
	if sb, ok := meta["storyboard"].(map[string]any); ok {
		if actor, ok := sb["actor"].(map[string]any); ok && isPresenter(call.Kind) {
			call.ActorURL = str(actor["url"])
			if f, ok := actor["seed"].(float64); ok {
				call.Seed = int64(f)
			}
		}
		call.Stills, call.StaticScenes = map[string]string{}, staticScenes(v)
		if stills, ok := sb["stills"].([]any); ok {
			for _, x := range stills {
				if st, ok := x.(map[string]any); ok && str(st["source"]) == "generated" && str(st["url"]) != "" {
					call.Stills[str(st["scene_id"])] = str(st["url"])
					// A still carrying the real logo sends its plain twin, the clip's fallback.
					if plain := str(st["plain_url"]); plain != "" {
						if call.PlainStills == nil {
							call.PlainStills = map[string]string{}
						}
						call.PlainStills[str(st["scene_id"])] = plain
					}
				}
			}
		}
	}
	if cache, ok := meta["scene_cache"].([]any); ok {
		call.SceneCache = cache
	}
	if music, ok := meta["music_cache"].(map[string]any); ok {
		call.MusicCache = music
	}
	return call
}

// offeringFacts is what the script may say about the offering: its own
// snapshot, nothing generated.
func offeringFacts(o map[string]any) string {
	var lines []string
	// A service has no pack to put on a shelf: the writer shows people using it (2026-12-04).
	if strings.EqualFold(strings.TrimSpace(str(o["type"])), "SERVICE") {
		lines = append(lines, "It is a service, not a boxed product: show people using it or being served, never the service as an object on a shelf.")
	}
	if p := offeringPrice(o); p != "" {
		lines = append(lines, "Price: "+p)
	}
	if d := strings.TrimSpace(str(o["description"])); d != "" {
		lines = append(lines, "About it: "+excerpt(d, 800))
	}
	if c := strings.TrimSpace(str(o["promo_code"])); c != "" {
		lines = append(lines, "Promotion code: "+c)
	}
	if e := strings.TrimSpace(str(o["ends_at"])); e != "" {
		if t, err := time.Parse(time.RFC3339, e); err == nil {
			e = t.Format("2 January 2006")
		}
		lines = append(lines, "Offer ends: "+e)
	}
	// The content planner's hook for this slot (worker plannerOffering): the writer opens with it,
	// so the approved calendar and the video agree (item 20 audit, 2026-12-03).
	if h := strings.TrimSpace(str(o["calendar_hook"])); h != "" {
		lines = append(lines, "Planned hook (from the approved content calendar): "+excerpt(h, 300))
	}
	// The day's "Made for you today" idea an autopilot run took (worker todayOffering): the angle,
	// audience and hook the marketing team chose for today.
	if a := strings.TrimSpace(str(o["today_angle"])); a != "" {
		lines = append(lines, "Today's idea from the marketing team (follow its angle and hook): "+excerpt(a, 600))
		if w := strings.TrimSpace(str(o["today_why"])); w != "" {
			lines = append(lines, "Why today: "+excerpt(w, 220))
		}
	}
	return strings.Join(lines, "\n")
}

// offeringPrice is the offering's price as shown, e.g. "KES 850".
func offeringPrice(o map[string]any) string {
	switch p := o["price"].(type) {
	case float64:
		if p > 0 {
			return fmt.Sprintf("KES %s", formatAmount(p))
		}
	case string:
		return strings.TrimSpace(p)
	}
	return ""
}

// formatAmount writes a price with thousands separators and no needless decimals.
func formatAmount(p float64) string {
	whole := int64(p)
	s := fmt.Sprintf("%d", whole)
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	if frac := p - float64(whole); frac > 0.004 {
		s += fmt.Sprintf(".%02d", int64(frac*100+0.5))
	}
	return s
}

// scriptText is every word a video ad shows or says, for the restricted-category flags.
func scriptText(copyFields map[string]any) []string {
	var out []string
	var script VideoScript
	if b, err := json.Marshal(copyFields["script"]); err == nil && json.Unmarshal(b, &script) == nil {
		out = append(out, script.Hooks...)
		for _, sc := range script.Scenes {
			out = append(out, sc.Voiceover, sc.Caption)
		}
	}
	if card, ok := copyFields["end_card"].(map[string]any); ok {
		for _, k := range []string{"headline", "subline", "cta"} {
			out = append(out, str(card[k]))
		}
	}
	return out
}

// toMap turns a struct into the JSON map ent stores.
func toMap(v any) map[string]any {
	b, _ := json.Marshal(v)
	out := map[string]any{}
	_ = json.Unmarshal(b, &out)
	return out
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// catalogPrice is the offering's price from the tenant's own catalogue (a knowledge base product,
// service, course or menu entry with the same name and a price) when the offering snapshot has
// none: the end card shows a real price or none, never an invented one.
func (s *Service) catalogPrice(ctx context.Context, tenantID uuid.UUID, offering map[string]any) string {
	name := strings.TrimSpace(str(offering["name"]))
	if name == "" {
		return ""
	}
	e, err := s.db.KnowledgeBaseEntry.Query().
		Where(knowledgebaseentry.TenantID(tenantID), knowledgebaseentry.TitleEqualFold(name),
			knowledgebaseentry.ProductPriceGT(0)).
		First(ctx)
	if err != nil || e.ProductPrice == nil {
		return ""
	}
	return "KES " + formatAmount(*e.ProductPrice)
}
