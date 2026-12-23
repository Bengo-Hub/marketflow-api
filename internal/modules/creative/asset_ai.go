package creative

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"entgo.io/ent/dialect/sql"
	"github.com/Bengo-Hub/httpware"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/creativebrief"
	"github.com/bengobox/marketflow-api/internal/ent/creativeversion"
	"github.com/bengobox/marketflow-api/internal/modules/brandimages"
	"github.com/bengobox/marketflow-api/internal/modules/marketingos"
	"github.com/bengobox/marketflow-api/internal/platform/reqid"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
)

// Pictures made with AI for the picture picker (owner, 2026-12-03, plan item 35). Like Google's
// Performance Max, when the business has no picture that fits the ad's offering, MarketFlow makes
// some from what it knows: the offering (name and description), the ad's own prompt, the brand
// brief (who it is for, how it sounds) and the local cue rules (the country's look, the realism
// line). marketflow-ai makes them on the poster scene routes with no words drawn and charges each
// at the poster price; they are kept as brand pictures marked Made with AI and appear in the picker
// ticked. Making them takes about a minute, so the request starts a job and answers at once; the
// Studio reads the picker again a bounded number of times until the job is done.

// AssetFromAI is a stored brand picture made with AI.
const AssetFromAI = "ai"

// aiPictureLabel is the plain words a picture made with AI carries in the picker.
const aiPictureLabel = "Made with AI"

// metaAIPictures is the brief metadata key holding the latest picture job.
const metaAIPictures = "ai_pictures"

// Picture job states.
const (
	AIJobRunning = "running"
	AIJobDone    = "done"
	AIJobFailed  = "failed"
)

// aiJobStale is how long a running job may take before it is reported as failed (a replica that
// stopped mid-job leaves it running).
const aiJobStale = 7 * time.Minute

// aiJobBudget bounds one job: marketflow-ai answers within its 240 s poster budget.
const aiJobBudget = 270 * time.Second

// pictureFormat is the shape pictures are made in: square crops well into every ad format.
const pictureFormat = "1080x1080"

// pictureTier is the poster tier pictures are made on: premium, the best quality route the
// platform's routing policy lists (marketflow-ai media/policy), charged at the premium poster price.
const pictureTier = "premium"

// FeatureAIPictures is the plan feature pictures made with AI need (owner, 2026-12-03): Lite and
// up, always paid from bought credits. Gating exempt people and the platform tenant pass
// (CheckVideoFeature). Until subscriptions-api's catalogue lists the code, it is allowed
// (NewFeatureGate), so nothing breaks before the catalogue change lands.
const FeatureAIPictures = "marketflow_ai_pictures"

// NewFeaturesPending are plan features the Studio checks before every plan may list them.
var NewFeaturesPending = []string{FeatureAIPictures, FeatureAdRemix, FeatureAdTactics, FeatureTeaserSeries}

// NewFeatureGate wraps the plan check: a feature in NewFeaturesPending that no plan in the
// catalogue lists yet is allowed; once any plan lists it, the tenant's plan decides. inCatalog
// answers whether any plan lists a feature, known false when the catalogue could not be read
// (then the check fails open, like the plan check itself).
func NewFeatureGate(has func(ctx context.Context, tenantID, feature string) bool,
	inCatalog func(ctx context.Context, feature string) (in, known bool)) func(ctx context.Context, tenantID, feature string) bool {
	return func(ctx context.Context, tenantID, feature string) bool {
		if has(ctx, tenantID, feature) {
			return true
		}
		for _, f := range NewFeaturesPending {
			if f == feature && inCatalog != nil {
				in, known := inCatalog(ctx, feature)
				return !known || !in
			}
		}
		return false
	}
}

// ErrAIPicturesUnavailable is a server that cannot make pictures (no marketflow-ai or storage).
var ErrAIPicturesUnavailable = errors.New("pictures cannot be made with AI right now")

// AIPictureJob is the state of the latest "Make pictures with AI" request of a brief.
type AIPictureJob struct {
	JobID      string   `json:"job_id"`
	Status     string   `json:"status"`
	Asked      int      `json:"asked"`
	Made       int      `json:"made"`
	StartedAt  string   `json:"started_at"`
	FinishedAt string   `json:"finished_at,omitempty"`
	Note       string   `json:"note,omitempty"`
	ImageIDs   []string `json:"image_ids,omitempty"`
	Credits    int      `json:"credits,omitempty"`
	// Stock is how many free stock photos were found first (asset_stock.go), StockIDs their ids.
	Stock    int      `json:"stock,omitempty"`
	StockIDs []string `json:"stock_ids,omitempty"`
}

// AIPictureStore keeps a made picture as a brand picture (brandimages.Service.AddMadeWithAI).
type AIPictureStore interface {
	AddMadeWithAI(ctx context.Context, tenantID uuid.UUID, data []byte, o brandimages.AIOrigin) (brandimages.View, error)
}

// BrandSource reads a tenant's brand brief (marketingos.Service.GetBrandContext).
type BrandSource func(ctx context.Context, tenantID uuid.UUID) (marketingos.BrandContext, error)

// AIPictureMaker asks marketflow-ai for pictures and keeps them.
type AIPictureMaker struct {
	db         *ent.Client
	store      AIPictureStore
	brand      BrandSource
	aiURL, key string
	hc         *http.Client
	logger     *zap.Logger
	nowFn      func() time.Time
	// spawn runs a job in the background; tests run it inline.
	spawn func(func())
	// stock searches free stock photos before any picture is made with AI; nil skips it.
	stock *StockSearcher
}

// WithStock turns on the free stock photo search before AI pictures.
func (m *AIPictureMaker) WithStock(s *StockSearcher) *AIPictureMaker {
	if m != nil {
		m.stock = s
	}
	return m
}

// hasStock reports whether free stock photos are searched before AI pictures.
func (f *AssetFinder) hasStock() bool {
	return f != nil && f.ai != nil && f.ai.stock != nil && len(f.ai.stock.Providers()) > 0
}

// NewAIPictureMaker builds the maker; nil when marketflow-ai or the store is missing.
func NewAIPictureMaker(db *ent.Client, store AIPictureStore, brand BrandSource, aiURL, key string, logger *zap.Logger) *AIPictureMaker {
	if strings.TrimSpace(aiURL) == "" || store == nil {
		return nil
	}
	return &AIPictureMaker{db: db, store: store, brand: brand, aiURL: strings.TrimSuffix(aiURL, "/"), key: key,
		hc: reqid.Client(aiJobBudget), logger: logger.Named("creative.ai_pictures"), nowFn: time.Now,
		spawn: func(fn func()) { go fn() }}
}

// WithAIPictures turns on "Make pictures with AI" in the picker.
func (f *AssetFinder) WithAIPictures(m *AIPictureMaker) *AssetFinder {
	f.ai = m
	return f
}

// aiCountFrom reads creative.asset_candidates ai_count: how many pictures one press makes at most.
func aiCountFrom(obj map[string]any) int {
	return intIn(obj["ai_count"], 1, 8, 4)
}

// pictureBrief is what a picture's scene is written from.
type pictureBrief struct {
	Name, Description, Price, AdPrompt, Hint string
	Audience, Positioning, Business, Country string
}

// pictureScenes are the kinds of picture asked for, in order: a varied set like an asset group.
var pictureScenes = []string{
	"%s being used by %s in a real everyday %s setting, eye-level photo",
	"Close-up photo of %s, showing its real detail and texture, in a %s setting",
	"%s happily enjoying %s together, candid photo in a %s setting",
	"Wide photo of %s at the place where %s is offered, in a %s setting, with %s",
	"Photo from above of %s laid out on a simple surface in a %s setting",
	"%s talking with a helpful staff member about %s, in a %s setting",
	"Detail photo of hands using %s, in a %s setting",
	"Photo of %s outdoors in a %s setting, soft natural daylight, with %s",
}

// excerpt keeps the first n characters of s on a word boundary.
func pictureExcerpt(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len([]rune(s)) <= n {
		return s
	}
	cut := string([]rune(s)[:n])
	if i := strings.LastIndex(cut, " "); i > n/2 {
		cut = cut[:i]
	}
	return strings.TrimRight(cut, " ,.;:")
}

// picturePrompts writes count scenes for the offering. The price is never asked for in the
// picture (no words are drawn); it stays in the caption.
func picturePrompts(b pictureBrief, count int) []string {
	subject := strings.TrimSpace(b.Name)
	if subject == "" {
		subject = pictureExcerpt(b.Description, 60)
	}
	if subject == "" {
		subject = pictureExcerpt(b.AdPrompt, 60)
	}
	if subject == "" {
		subject = "the business's offering"
	}
	people := "local customers"
	if a := strings.TrimSpace(b.Audience); a != "" {
		people = pictureExcerpt(a, 80)
	}
	setting := "local"
	if c := strings.TrimSpace(b.Country); c != "" {
		setting = c
	}
	locals := "local people"
	if c := strings.TrimSpace(b.Country); c != "" {
		locals = "people from " + c
	}
	var context []string
	if d := pictureExcerpt(b.Description, 220); d != "" && d != subject {
		context = append(context, "About it: "+d+".")
	}
	if p := pictureExcerpt(b.AdPrompt, 220); p != "" {
		context = append(context, "The ad says: "+p+".")
	}
	if p := pictureExcerpt(b.Positioning, 160); p != "" {
		context = append(context, "The business: "+p+".")
	}
	if h := pictureExcerpt(b.Hint, 200); h != "" {
		context = append(context, "The owner asks for: "+h+".")
	}
	context = append(context, "Show "+locals+" where people appear, each with their own face and build.")
	out := make([]string, 0, count)
	for i := 0; i < count; i++ {
		var scene string
		switch i % len(pictureScenes) {
		case 0:
			scene = fmt.Sprintf(pictureScenes[0], subject, people, setting)
		case 1:
			scene = fmt.Sprintf(pictureScenes[1], subject, setting)
		case 2:
			scene = fmt.Sprintf(pictureScenes[2], capitalise(people), subject, setting)
		case 3:
			scene = fmt.Sprintf(pictureScenes[3], subject, subject, setting, locals)
		case 4:
			scene = fmt.Sprintf(pictureScenes[4], subject, setting)
		case 5:
			scene = fmt.Sprintf(pictureScenes[5], capitalise(people), subject, setting)
		case 6:
			scene = fmt.Sprintf(pictureScenes[6], subject, setting)
		default:
			scene = fmt.Sprintf(pictureScenes[7], subject, setting, locals)
		}
		out = append(out, scene+". "+strings.Join(context, " "))
	}
	return out
}

func capitalise(s string) string {
	if s == "" {
		return s
	}
	r := []rune(s)
	return strings.ToUpper(string(r[0])) + string(r[1:])
}

// pictureTags are the offering's words a made picture is tagged with, so the picker's fit and a
// video's scene matching know what it shows.
func pictureTags(name, description string) []string {
	seen := map[string]bool{}
	var out []string
	for _, w := range strings.FieldsFunc(strings.ToLower(name+" "+pictureExcerpt(description, 120)), func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-')
	}) {
		if len(w) < 3 || fitStopWords[w] || seen[w] {
			continue
		}
		seen[w] = true
		out = append(out, w)
		if len(out) == 10 {
			break
		}
	}
	return append(out, "made_with_ai")
}

// pictureCaption is the short summary kept with a made picture.
func pictureCaption(b pictureBrief, scene string) string {
	c := "Made with AI for " + firstNonEmpty(strings.TrimSpace(b.Name), "this ad")
	if p := strings.TrimSpace(b.Price); p != "" {
		c += " (" + p + ")"
	}
	return c + ": " + pictureExcerpt(scene, 200)
}

// readAIJob is the brief's latest picture job; a running one older than aiJobStale reads failed.
func readAIJob(meta map[string]any, now time.Time) *AIPictureJob {
	raw, ok := meta[metaAIPictures]
	if !ok {
		return nil
	}
	b, err := json.Marshal(raw)
	if err != nil {
		return nil
	}
	var j AIPictureJob
	if json.Unmarshal(b, &j) != nil || j.JobID == "" {
		return nil
	}
	if j.Status == AIJobRunning {
		if t, err := time.Parse(time.RFC3339, j.StartedAt); err != nil || now.Sub(t) > aiJobStale {
			j.Status = AIJobFailed
			j.Note = "Making pictures took too long. Nothing was charged for pictures that were not made. Try again."
		}
	}
	return &j
}

// setAIJob writes the brief's picture job in one UPDATE that keeps every other metadata key.
func setAIJob(ctx context.Context, db *ent.Client, briefID uuid.UUID, j AIPictureJob) error {
	data, err := json.Marshal(j)
	if err != nil {
		return err
	}
	col := creativebrief.FieldMetadata
	return db.CreativeBrief.Update().Where(creativebrief.ID(briefID)).
		Modify(func(u *sql.UpdateBuilder) {
			u.Set(col, sql.ExprFunc(func(b *sql.Builder) {
				b.WriteString("jsonb_set(COALESCE(" + col + ", '{}'::jsonb), '{" + metaAIPictures + "}', ")
				b.Arg(string(data))
				b.WriteString("::jsonb)")
			}))
		}).Exec(ctx)
}

// addStock appends stock photos to the brief's list in one UPDATE that keeps every other key.
func addStock(ctx context.Context, db *ent.Client, briefID uuid.UUID, list []StockPhoto) error {
	data, err := json.Marshal(list)
	if err != nil {
		return err
	}
	col := creativebrief.FieldMetadata
	return db.CreativeBrief.Update().Where(creativebrief.ID(briefID)).
		Modify(func(u *sql.UpdateBuilder) {
			u.Set(col, sql.ExprFunc(func(b *sql.Builder) {
				b.WriteString("jsonb_set(COALESCE(" + col + ", '{}'::jsonb), '{" + metaStockPictures + "}', COALESCE(" + col + "->'" + metaStockPictures + "', '[]'::jsonb) || ")
				b.Arg(string(data))
				b.WriteString("::jsonb)")
			}))
		}).Exec(ctx)
}

// Which ad a picture job is for: a poster takes maxPhotos pictures, a video ad maxAdPhotos.
const (
	AINeedPoster = "poster"
	AINeedVideo  = "video"
)

// aiNeed is how many pictures each kind of ad still needs (owner, 2026-12-03: make only what is
// needed): its photo limit minus the pictures already offered that fit the offering, never below 0.
func aiNeed(c AssetCandidates) map[string]int {
	fits := 0
	for _, x := range c.Candidates {
		if x.Fits {
			fits++
		}
	}
	return map[string]int{
		AINeedPoster: max(c.Limits["poster_photos"]-fits, 0),
		AINeedVideo:  max(c.Limits["video_photos"]-fits, 0),
	}
}

// aiCount is how many pictures one press makes: what the ad still needs, never more, and never
// more than the client asked for or the configured most (ai_count). The client's number is only
// ever a cap, never trusted to raise it.
func aiCount(need, asked, most int) int {
	n := min(need, most)
	if asked > 0 {
		n = min(n, asked)
	}
	return max(n, 0)
}

// Generate starts a picture job for the brief and answers the candidates with the job running.
// kind is AINeedPoster or AINeedVideo; asked is the client's count (a cap only). A job already
// running is not started again, and nothing is made when the ad already has enough fitting
// pictures. Free stock photos are looked for first; aiAllowed says whether the rest may be made
// with AI (the plan and paid credits allow it).
func (f *AssetFinder) Generate(ctx context.Context, tenantID, briefID uuid.UUID, kind string, asked int, hint string, aiAllowed bool) (AssetCandidates, error) {
	if f.ai == nil {
		return AssetCandidates{}, ErrAIPicturesUnavailable
	}
	b, err := f.db.CreativeBrief.Query().Where(creativebrief.ID(briefID), creativebrief.TenantID(tenantID)).Only(ctx)
	if err != nil {
		return AssetCandidates{}, err
	}
	now, err := f.Candidates(ctx, tenantID, briefID)
	if err != nil {
		return now, err
	}
	if j := now.AIJob; j != nil && j.Status == AIJobRunning {
		return now, nil
	}
	if kind != AINeedVideo {
		kind = AINeedPoster
	}
	most := aiCountFrom(svcconfig.Object(ctx, f.db, tenantID, AssetCandidatesKey))
	count := aiCount(now.AINeed[kind], asked, most)
	if count == 0 {
		now.Notes = append(now.Notes, "You already have enough pictures that fit this ad, so none were made.")
		return now, nil
	}
	pb := f.ai.briefFor(ctx, tenantID, b, hint)
	job := AIPictureJob{JobID: uuid.NewString(), Status: AIJobRunning, Asked: count, StartedAt: f.ai.nowFn().UTC().Format(time.RFC3339)}
	if err := setAIJob(ctx, f.db, briefID, job); err != nil {
		return AssetCandidates{}, err
	}
	cues := localCuesFor(ctx, f.db, tenantID)
	have := map[string]bool{}
	for _, p := range readStock(b.Metadata) {
		have[p.ID] = true
	}
	f.ai.spawn(func() {
		jctx, cancel := context.WithTimeout(context.Background(), aiJobBudget+60*time.Second)
		defer cancel()
		f.ai.fill(jctx, tenantID, briefID, job, pb, cues, have, aiAllowed)
	})
	return f.Candidates(ctx, tenantID, briefID)
}

// briefFor gathers what the pictures are written from.
func (m *AIPictureMaker) briefFor(ctx context.Context, tenantID uuid.UUID, b *ent.CreativeBrief, hint string) pictureBrief {
	pb := pictureBrief{Name: firstNonEmpty(str(b.Offering["name"]), strings.TrimSpace(b.Title)), Description: str(b.Offering["description"]),
		Price: priceText(b.Offering), AdPrompt: m.adPrompt(ctx, b.ID), Hint: hint, Audience: strings.TrimSpace(b.Audience)}
	if m.brand != nil {
		if bc, err := m.brand(ctx, tenantID); err == nil {
			if len(bc.Audience) > 0 && pb.Audience == "" {
				pb.Audience = bc.Audience[0]
			}
			pb.Positioning = bc.Positioning
		}
	}
	if t, err := m.db.Tenant.Get(ctx, tenantID); err == nil {
		pb.Business = t.Name
		if t.Country != nil {
			pb.Country = countryNames[strings.ToUpper(strings.TrimSpace(*t.Country))]
		}
	}
	return pb
}

// adPrompt is the ad's own words about what it shows: the visual line of the brief's latest
// version, "" when it has none yet.
func (m *AIPictureMaker) adPrompt(ctx context.Context, briefID uuid.UUID) string {
	v, err := m.db.CreativeVersion.Query().Where(creativeversion.BriefID(briefID)).
		Order(ent.Desc(creativeversion.FieldCreatedAt)).First(ctx)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(str(v.Copy["prompt"]))
}

// priceText is the offering's price as the owner reads it ("KES 850"), "" when unknown.
func priceText(o map[string]any) string {
	var p string
	switch t := o["price"].(type) {
	case string:
		p = strings.TrimSpace(t)
	case float64:
		if t > 0 {
			p = fmt.Sprintf("%.0f", t)
		}
	}
	if p == "" {
		return ""
	}
	if c := strings.TrimSpace(str(o["currency"])); c != "" && !strings.Contains(p, c) {
		return c + " " + p
	}
	return p
}

// picturesCall is marketflow-ai's POST /api/v1/internal/creative/pictures body.
type picturesCall struct {
	TenantID  string     `json:"tenant_id"`
	JobID     string     `json:"job_id"`
	Prompts   []string   `json:"prompts"`
	Format    string     `json:"format"`
	Tier      string     `json:"tier"`
	LocalCues *localCues `json:"local_cues,omitempty"`
}

// picturesReply is its 200 answer.
type picturesReply struct {
	Pictures []struct {
		Index   int    `json:"index"`
		Prompt  string `json:"prompt"`
		JPEG    string `json:"jpeg_base64"`
		Credits int    `json:"credits"` // what this picture was charged
	} `json:"pictures"`
	NotCovered     int `json:"not_covered"`
	CreditsCharged int `json:"credits_charged"`
}

// errPicturesNoCredits is a 402 from marketflow-ai.
var errPicturesNoCredits = errors.New("not enough AI credits")

// fill finds the pictures the ad needs: free stock photos first, then, for what is still missing
// and only when aiAllowed, pictures made with AI. The outcome is recorded on the brief.
func (m *AIPictureMaker) fill(ctx context.Context, tenantID, briefID uuid.UUID, job AIPictureJob, pb pictureBrief, cues *localCues, have map[string]bool, aiAllowed bool) {
	if m.stock != nil {
		found := m.stock.findStock(ctx, pb, job.Asked, have)
		if len(found) > 0 {
			now := m.nowFn().UTC().Format(time.RFC3339)
			for i := range found {
				found[i].AddedAt = now
				m.stock.MarkUsed(ctx, found[i])
				job.StockIDs = append(job.StockIDs, found[i].ID)
			}
			if err := addStock(context.WithoutCancel(ctx), m.db, briefID, found); err != nil {
				m.logger.Warn("stock photos not kept", zap.String("job_id", job.JobID), zap.Error(err))
				job.StockIDs = nil
			}
			job.Stock = len(job.StockIDs)
		}
	}
	rest := job.Asked - job.Stock
	var aiNote string
	switch {
	case rest > 0 && aiAllowed:
		aiNote = m.makeAI(ctx, tenantID, &job, pb, picturePrompts(pb, rest), cues)
	case rest > 0 && job.Stock > 0:
		aiNote = fmt.Sprintf("Found %d free stock photo%s. Making the rest with AI needs a plan that includes it and bought AI credits.", job.Stock, plural(job.Stock))
	case rest > 0:
		aiNote = "No free stock photos fit this ad, and making pictures with AI needs a plan that includes it and bought AI credits."
	}
	job.Status = AIJobDone
	if job.Stock+job.Made == 0 {
		job.Status = AIJobFailed
	}
	job.Note = aiNote
	job.FinishedAt = m.nowFn().UTC().Format(time.RFC3339)
	if err := setAIJob(context.WithoutCancel(ctx), m.db, briefID, job); err != nil {
		m.logger.Warn("picture job not recorded", zap.String("job_id", job.JobID), zap.Error(err))
	}
}

func plural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}

// makeAI asks marketflow-ai for one picture per prompt and keeps each one; it returns a note for
// the owner when not every picture was made.
func (m *AIPictureMaker) makeAI(ctx context.Context, tenantID uuid.UUID, job *AIPictureJob, pb pictureBrief, prompts []string, cues *localCues) string {
	// Only as many pictures as the library can keep are made and paid for: a picture made into a
	// full library was charged and then thrown away (hadia, 2026-12-05).
	if r, ok := m.store.(interface {
		PhotoRoom(ctx context.Context, tenantID uuid.UUID) (int, bool)
	}); ok {
		if room, known := r.PhotoRoom(ctx, tenantID); known {
			if room == 0 {
				return "Your picture library is full. Remove some pictures in Brand images, then try again. Nothing was charged."
			}
			if room < len(prompts) {
				prompts = prompts[:room]
			}
		}
	}
	// The best quality the platform's routes allow (owner, 2026-12-03): the premium poster tier,
	// one picture per needed slot, no extra variants.
	reply, err := m.call(ctx, picturesCall{TenantID: tenantID.String(), JobID: job.JobID, Prompts: prompts,
		Format: pictureFormat, Tier: pictureTier, LocalCues: cues})
	if err != nil {
		m.logger.Warn("pictures not made", zap.String("job_id", job.JobID), zap.Error(err))
		if errors.Is(err, errPicturesNoCredits) {
			return creditsUsedUp
		}
		return "The pictures could not be made with AI just now. Nothing was charged. Try again in a few minutes."
	}
	job.Credits = reply.CreditsCharged
	full, refunded := false, 0
	for _, p := range reply.Pictures {
		data, err := base64.StdEncoding.DecodeString(p.JPEG)
		if err == nil {
			scene := p.Prompt
			if scene == "" && p.Index >= 0 && p.Index < len(prompts) {
				scene = prompts[p.Index]
			}
			var v brandimages.View
			if v, err = m.store.AddMadeWithAI(ctx, tenantID, data, brandimages.AIOrigin{Caption: pictureCaption(pb, scene), Tags: pictureTags(pb.Name, pb.Description)}); err == nil {
				job.ImageIDs = append(job.ImageIDs, v.ID)
				continue
			}
		}
		// Charged and not kept: the library filled while the pictures were made (the room check
		// ran first), or the save failed. Its credits go back.
		full = full || errors.Is(err, brandimages.ErrFull)
		m.logger.Warn("made picture not kept", zap.String("job_id", job.JobID), zap.Int("index", p.Index), zap.Error(err))
		if p.Credits > 0 && m.refundPicture(ctx, tenantID, job.JobID, p.Index) {
			job.Credits -= p.Credits
			refunded++
		}
	}
	job.Made = len(job.ImageIDs)
	switch {
	case job.Made == 0 && full && refunded > 0:
		return "Your picture library filled up while the pictures were made. Remove some pictures in Brand images, then try again. The credits for them were returned."
	case job.Made == 0 && full:
		return "Your picture library is full. Remove some pictures in Brand images, then try again."
	case job.Made == 0 && refunded > 0:
		return "The pictures could not be kept just now. Their credits were returned. Try again in a few minutes."
	case job.Made == 0:
		return "The pictures could not be kept just now. Try again in a few minutes."
	case refunded > 0:
		return fmt.Sprintf("%d of %d pictures were kept. The library filled up or a save failed for the rest, and their credits were returned.", job.Made, len(prompts))
	case reply.NotCovered > 0:
		return fmt.Sprintf("%d of %d pictures were made with AI. Your AI credits did not cover the rest.", job.Made, len(prompts))
	case job.Made < len(prompts):
		return fmt.Sprintf("%d of %d pictures were made with AI. Nothing was charged for the rest.", job.Made, len(prompts))
	}
	return ""
}

// refundPicture asks marketflow-ai to return one picture's charge, by the picture's own key, after
// it could not be kept. It reports whether the refund went through; a failure is logged, and the
// owner's note then does not claim the credits came back.
func (m *AIPictureMaker) refundPicture(ctx context.Context, tenantID uuid.UUID, jobID string, index int) bool {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	body, _ := json.Marshal(map[string]string{"tenant_id": tenantID.String()})
	url := fmt.Sprintf("%s/api/v1/internal/creative/pictures/%s/%d/refund", m.aiURL, jobID, index)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return false
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(httpware.HeaderAPIKey, m.key)
	req.Header.Set("X-Tenant-ID", tenantID.String())
	resp, err := m.hc.Do(req)
	if err != nil {
		m.logger.Error("picture not kept, refund not sent", zap.String("job_id", jobID), zap.Int("index", index), zap.Error(err))
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		m.logger.Error("picture not kept, refund refused", zap.String("job_id", jobID), zap.Int("index", index), zap.Int("status", resp.StatusCode))
		return false
	}
	return true
}

func (m *AIPictureMaker) call(ctx context.Context, body picturesCall) (*picturesReply, error) {
	buf, _ := json.Marshal(body)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, m.aiURL+"/api/v1/internal/creative/pictures", bytes.NewReader(buf))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(httpware.HeaderAPIKey, m.key)
	req.Header.Set("X-Tenant-ID", body.TenantID)
	resp, err := m.hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 48<<20))
	switch {
	case resp.StatusCode == http.StatusPaymentRequired:
		return nil, errPicturesNoCredits
	case resp.StatusCode != http.StatusOK:
		return nil, fmt.Errorf("marketflow-ai %d", resp.StatusCode)
	}
	var out picturesReply
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, fmt.Errorf("marketflow-ai sent an unreadable pictures reply: %w", err)
	}
	return &out, nil
}
