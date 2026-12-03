package creative

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	authclient "github.com/Bengo-Hub/shared-auth-client"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/modules/brandimages"
)

func TestPicturePromptsFromTheOfferingAndBrand(t *testing.T) {
	b := pictureBrief{Name: "Kids coding bootcamp", Description: "Children aged 8 to 14 learn Scratch and Python in small classes.",
		Price: "KES 4,500", AdPrompt: "Kids building their first game", Hint: "a girl at a laptop",
		Audience: "parents of school children in Nairobi", Positioning: "A coding school for children", Country: "Kenya"}
	got := picturePrompts(b, 3)
	if len(got) != 3 {
		t.Fatalf("asked 3, got %d", len(got))
	}
	for i, p := range got {
		for _, want := range []string{"Kids coding bootcamp", "Kenya", "Scratch and Python", "Kids building their first game", "a girl at a laptop", "people from Kenya"} {
			if !strings.Contains(p, want) {
				t.Errorf("prompt %d misses %q: %s", i, want, p)
			}
		}
		if strings.Contains(p, "4,500") || strings.Contains(p, "KES") {
			t.Errorf("prompt %d asks for the price, which would be drawn as words: %s", i, p)
		}
	}
	if got[0] == got[1] || got[1] == got[2] {
		t.Fatal("the pictures are not varied")
	}
	if !strings.Contains(got[0], "parents of school children in Nairobi") {
		t.Fatalf("the audience is not in the scene: %s", got[0])
	}
	// No name at all still makes a scene from what is known.
	if p := picturePrompts(pictureBrief{Description: "Fresh mandazi every morning"}, 1)[0]; !strings.Contains(p, "Fresh mandazi") || !strings.Contains(p, "local") {
		t.Fatalf("no name: %s", p)
	}
	if c := pictureCaption(b, got[0]); !strings.HasPrefix(c, "Made with AI for Kids coding bootcamp (KES 4,500): ") {
		t.Fatalf("caption = %q", c)
	}
	tags := pictureTags(b.Name, b.Description)
	if tags[len(tags)-1] != "made_with_ai" || !containsStr(tags, "coding") || !containsStr(tags, "scratch") || containsStr(tags, "with") {
		t.Fatalf("tags = %v", tags)
	}
}

func containsStr(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// Owner rule (2026-12-03): make only what the ad still needs; the client's number is a cap only.
func TestAICountMakesOnlyWhatIsNeeded(t *testing.T) {
	cases := []struct{ need, asked, most, want int }{
		{3, 0, 4, 3},  // needs 4, one fits: make 3
		{3, 10, 8, 3}, // the client cannot raise it
		{3, 2, 8, 2},  // the client may ask for fewer
		{8, 0, 4, 4},  // never more than ai_count
		{0, 5, 4, 0},  // enough pictures fit: none made
		{-1, 0, 4, 0},
	}
	for _, c := range cases {
		if got := aiCount(c.need, c.asked, c.most); got != c.want {
			t.Errorf("aiCount(%d, %d, %d) = %d, want %d", c.need, c.asked, c.most, got, c.want)
		}
	}
	c := AssetCandidates{Limits: map[string]int{"poster_photos": 4, "video_photos": 8}, Candidates: []AssetCandidate{
		{Fits: true}, {Fits: false}, {Fits: true},
	}}
	if n := aiNeed(c); n[AINeedPoster] != 2 || n[AINeedVideo] != 6 {
		t.Fatalf("need = %v, want poster 2 and video 6", n)
	}
	for i := 0; i < 6; i++ {
		c.Candidates = append(c.Candidates, AssetCandidate{Fits: true})
	}
	if n := aiNeed(c); n[AINeedPoster] != 0 || n[AINeedVideo] != 0 {
		t.Fatalf("need with 8 fitting = %v, want 0", n)
	}
	if aiCountFrom(nil) != 4 || aiCountFrom(map[string]any{"ai_count": float64(6)}) != 6 || aiCountFrom(map[string]any{"ai_count": float64(20)}) != 4 {
		t.Fatal("ai_count setting not read within 1 to 8")
	}
}

func TestBrandPicturesOfferAIAndKeepGoogleOut(t *testing.T) {
	tid := uuid.New()
	img := func(id, madeBy string) map[string]any {
		return map[string]any{"id": id, "key": brandimages.Prefix(tid) + "2026/12/" + id + ".jpg", "made_by": madeBy,
			"caption": "Made with AI for Kids coding bootcamp", "tags": []any{"coding", "made_with_ai"}}
	}
	meta := map[string]any{brandimages.MetadataKey: []any{img("own", ""), img("ai1", brandimages.MadeByAI), img("g1", brandimages.MadeByGoogle)}}
	got := (&AssetFinder{}).brandPictures(meta, tid)
	ids := map[string]brandPic{}
	for _, p := range got {
		ids[p.ID] = p
	}
	if _, ok := ids["g1"]; ok {
		t.Fatal("a Google-made picture was offered")
	}
	if ids["own"].ID == "" || ids["ai1"].MadeBy != brandimages.MadeByAI || ids["ai1"].From != aiPictureLabel {
		t.Fatalf("brand pictures = %+v", got)
	}

	sign := func(keys []string) []string {
		out := make([]string, len(keys))
		for i, k := range keys {
			out[i] = "https://files.example/" + k
		}
		return out
	}
	reads := pageReads{Website: []brandimages.Pick{{URL: "https://site.example/team-photo.jpg", Alt: "our team"}}}
	out := assembleFor([]string{"https://shop.example/kids.jpg"}, reads, got, defaultAssetRules, sign, "Kids coding bootcamp", "")
	if len(out.Candidates) < 2 || out.Candidates[0].Source != AssetFromOffering || out.Candidates[1].Source != AssetFromAI ||
		!out.Candidates[1].Fits || !out.Candidates[1].Preselected || out.Candidates[1].From != aiPictureLabel {
		t.Fatalf("an AI picture for the offering is not right after its own photos, ticked: %+v", out.Candidates)
	}
	// With no offering words, the AI picture still counts as fitting.
	out = assembleFor(nil, pageReads{}, got, defaultAssetRules, sign, "", "")
	for _, c := range out.Candidates {
		if c.Source == AssetFromAI && !c.Fits {
			t.Fatalf("AI picture without offering words: %+v", c)
		}
	}
}

func TestReadAIJobStaleAndMarked(t *testing.T) {
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	meta := map[string]any{metaAIPictures: map[string]any{"job_id": "j", "status": AIJobRunning, "asked": 3,
		"started_at": now.Add(-time.Minute).Format(time.RFC3339)}}
	if j := readAIJob(meta, now); j == nil || j.Status != AIJobRunning {
		t.Fatalf("fresh job = %+v", j)
	}
	if j := readAIJob(meta, now.Add(10*time.Minute)); j.Status != AIJobFailed || j.Note == "" {
		t.Fatalf("stale job = %+v", j)
	}
	if readAIJob(map[string]any{}, now) != nil {
		t.Fatal("no job read as one")
	}
	out := AssetCandidates{AIJob: &AIPictureJob{ImageIDs: []string{"x"}}, Candidates: []AssetCandidate{{BrandImageID: "x"}, {BrandImageID: "y"}}}
	markJobPictures(&out)
	if !out.Candidates[0].Preselected || !out.Candidates[0].Fits || out.Candidates[1].Preselected {
		t.Fatalf("job pictures not ticked: %+v", out.Candidates)
	}
}

// The plan gate and the paid credits gate refuse before anything is made; nothing reaches the
// finder (whose database is nil here, so reaching it would panic).
func TestGenerateAssetsGates(t *testing.T) {
	tid := uuid.New()
	plan := map[string]bool{}
	balance := 0
	s := NewService(nil, zap.NewNop()).
		WithFeatureCheck(func(_ context.Context, _, feature string) bool { return plan[feature] }).
		WithCreditBalance(func(context.Context, uuid.UUID) (int, bool) { return balance, true })
	h := NewHandler(s, nil, nil, zap.NewNop())
	r := chi.NewRouter()
	r.Post("/creative/briefs/{id}/assets/generate", h.GenerateAssets)
	call := func(claims *authclient.Claims) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/creative/briefs/"+uuid.NewString()+"/assets/generate", strings.NewReader(`{"for":"poster","count":3}`))
		req.Header.Set("X-Tenant-ID", tid.String())
		if claims != nil {
			req = req.WithContext(authclient.ContextWithClaims(req.Context(), claims))
		}
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		return rec
	}
	if rec := call(nil); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("not wired = %d", rec.Code)
	}
	h.Assets = &AssetFinder{ai: &AIPictureMaker{}}
	rec := call(nil)
	var body struct {
		Code    string         `json:"code"`
		Details map[string]any `json:"details"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	if rec.Code != http.StatusForbidden || body.Code != "feature_not_in_plan" || body.Details["feature"] != FeatureAIPictures {
		t.Fatalf("plan without AI pictures = %d %s", rec.Code, rec.Body)
	}
	plan[FeatureAIPictures] = true
	if rec := call(nil); rec.Code != http.StatusPaymentRequired || !strings.Contains(rec.Body.String(), CreditsExhaustedCode) {
		t.Fatalf("no paid credits = %d %s", rec.Code, rec.Body)
	}
	// A gating exempt person (the platform owner) passes both gates and reaches the finder.
	plan[FeatureAIPictures] = false
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("an exempt person did not reach the finder")
			}
		}()
		call(&authclient.Claims{TenantID: tid.String(), IsPlatformOwner: true})
	}()
}

// fakeAIStore keeps what the job stores.
type fakeAIStore struct {
	mu   sync.Mutex
	got  []brandimages.AIOrigin
	data [][]byte
}

func (f *fakeAIStore) AddMadeWithAI(_ context.Context, _ uuid.UUID, data []byte, o brandimages.AIOrigin) (brandimages.View, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.got, f.data = append(f.got, o), append(f.data, data)
	return brandimages.View{ID: uuid.NewString()}, nil
}

// The whole job against a fake marketflow-ai: the count is what the ad needs, the request carries
// the scenes, the premium tier and the local cues, and the pictures are kept with captions and tags.
func TestGenerateMakesWhatTheAdNeeds(t *testing.T) {
	db := openDB(t)
	ctx := context.Background()
	tid := tenantRow(t, db, map[string]any{})
	s := NewService(db, zap.NewNop())
	b := newBrief(t, s, tid) // one offering photo, which fits

	var asked picturesCall
	ai := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/internal/creative/pictures" || r.Header.Get("X-API-Key") != "k" {
			http.Error(w, "wrong call", http.StatusNotFound)
			return
		}
		_ = json.NewDecoder(r.Body).Decode(&asked)
		var pics []map[string]any
		for i, p := range asked.Prompts {
			pics = append(pics, map[string]any{"index": i, "prompt": p, "jpeg_base64": base64.StdEncoding.EncodeToString([]byte("jpeg"))})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"pictures": pics, "credits_charged": 5 * len(pics)})
	}))
	defer ai.Close()
	store := &fakeAIStore{}
	m := NewAIPictureMaker(db, store, nil, ai.URL, "k", zap.NewNop())
	m.spawn = func(fn func()) { fn() }
	f := NewAssetFinder(db, nil, nil, nil, zap.NewNop()).WithAIPictures(m)

	if _, err := f.Generate(ctx, tid, b.ID, AINeedPoster, 10, "a jar on a market stall", true); err != nil {
		t.Fatal(err)
	}
	if len(asked.Prompts) != 3 || asked.Tier != pictureTier || asked.LocalCues == nil || asked.Format != pictureFormat {
		t.Fatalf("asked marketflow-ai for %d pictures (tier %q): want the 3 a poster still needs", len(asked.Prompts), asked.Tier)
	}
	if !strings.Contains(asked.Prompts[0], "Shea butter 250g") || !strings.Contains(asked.Prompts[0], "a jar on a market stall") {
		t.Fatalf("scene = %s", asked.Prompts[0])
	}
	if len(store.got) != 3 || !strings.HasPrefix(store.got[0].Caption, "Made with AI for Shea butter 250g") {
		t.Fatalf("kept %+v", store.got)
	}
	got, _ := db.CreativeBrief.Get(ctx, b.ID)
	j := readAIJob(got.Metadata, time.Now())
	if j == nil || j.Status != AIJobDone || j.Made != 3 || j.Credits != 15 || len(j.ImageIDs) != 3 {
		t.Fatalf("job = %+v", j)
	}
	if got.Metadata["brand"] == nil {
		t.Fatal("recording the job dropped the brief's other metadata")
	}
}

// The new plan feature is allowed until any plan in the catalogue lists it; then the plan decides.
// Other features are never let through by it.
func TestNewFeatureGateAllowsAFeatureTheCatalogueLacks(t *testing.T) {
	ctx := context.Background()
	plan := map[string]bool{}
	has := func(_ context.Context, _, f string) bool { return plan[f] }
	var inCat, known bool
	gate := NewFeatureGate(has, func(context.Context, string) (bool, bool) { return inCat, known })

	known = true
	if !gate(ctx, "t", FeatureAIPictures) {
		t.Fatal("not in the catalogue yet: refused")
	}
	inCat = true
	if gate(ctx, "t", FeatureAIPictures) {
		t.Fatal("in the catalogue and not in the plan: allowed")
	}
	plan[FeatureAIPictures] = true
	if !gate(ctx, "t", FeatureAIPictures) {
		t.Fatal("in the plan: refused")
	}
	known, inCat = false, false
	if gate(ctx, "t", FeatureVideoPresenter) {
		t.Fatal("a video feature the plan lacks was let through")
	}
	plan[FeatureAIPictures] = false
	if !gate(ctx, "t", FeatureAIPictures) {
		t.Fatal("catalogue unreadable: the check should fail open")
	}
}

func TestGenerateWithoutMakerIsUnavailable(t *testing.T) {
	if _, err := (&AssetFinder{}).Generate(context.Background(), uuid.New(), uuid.New(), "", 0, "", false); !errors.Is(err, ErrAIPicturesUnavailable) {
		t.Fatalf("err = %v", err)
	}
}
