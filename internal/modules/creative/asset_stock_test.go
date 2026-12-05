package creative

import (
	"context"
	"encoding/base64"
	"encoding/json"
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
)

// fakeStock is Pexels and Unsplash in one test server.
type fakeStock struct {
	mu        sync.Mutex
	pexels    []map[string]any
	unsplash  []map[string]any
	pexelsHit int
	unsHit    int
	downloads []string
	limit     bool // Pexels answers 429
	auth      map[string]string
}

func (f *fakeStock) server(t *testing.T) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.auth == nil {
			f.auth = map[string]string{}
		}
		switch {
		case r.URL.Path == "/v1/search":
			f.pexelsHit++
			f.auth["pexels"] = r.Header.Get("Authorization")
			if f.limit {
				w.Header().Set("Retry-After", "60")
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"photos": f.pexels})
		case r.URL.Path == "/search/photos":
			f.unsHit++
			f.auth["unsplash"] = r.Header.Get("Authorization")
			_ = json.NewEncoder(w).Encode(map[string]any{"results": f.unsplash})
		case strings.HasSuffix(r.URL.Path, "/download"):
			f.downloads = append(f.downloads, r.URL.Path)
			_, _ = w.Write([]byte(`{"url":"x"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func (f *fakeStock) pexelsCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.pexelsHit
}

func (f *fakeStock) downloaded() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.downloads...)
}

func (f *fakeStock) setLimit(on bool) {
	f.mu.Lock()
	f.limit = on
	f.mu.Unlock()
}

func pexelsPhoto(id int, alt string) map[string]any {
	return map[string]any{"id": id, "width": 4000, "height": 3000, "url": "https://www.pexels.com/photo/x-" + alt, "alt": alt,
		"photographer": "Amani Otieno", "photographer_url": "https://www.pexels.com/@amani",
		"src": map[string]any{"large2x": "https://images.pexels.com/photos/" + alt + ".jpeg"}}
}

func unsplashPhoto(id, alt, download string) map[string]any {
	return map[string]any{"id": id, "width": 4000, "height": 3000, "alt_description": alt,
		"urls":  map[string]any{"regular": "https://images.unsplash.com/photo-" + id},
		"links": map[string]any{"html": "https://unsplash.com/photos/" + id, "download_location": download},
		"user":  map[string]any{"name": "Wanjiru K", "links": map[string]any{"html": "https://unsplash.com/@wanjiru"}}}
}

func testSearcher(base string, pexels, unsplash string) *StockSearcher {
	s := NewStockSearcher(pexels, unsplash, "marketflow", nil, zap.NewNop())
	if s != nil {
		s.pexelsBase, s.unsplashBase = base, base
		s.hc = http.DefaultClient
	}
	return s
}

func TestStockSearcherKeysDecideProviders(t *testing.T) {
	// No env key: no provider, until a key is saved in the Providers page (it wins over the env).
	none := NewStockSearcher("", " ", "", nil, zap.NewNop())
	if len(none.Providers()) != 0 {
		t.Fatal("no keys must mean no provider")
	}
	saved := map[string]string{StockPexels: "saved-p"}
	none.WithSavedKeys(func(p string) string { return saved[p] })
	if got := none.Providers(); len(got) != 1 || got[0] != StockPexels || none.key(StockPexels) != "saved-p" {
		t.Fatalf("a saved key turns its provider on: %v", got)
	}
	if k := NewStockSearcher("env-p", "", "", nil, zap.NewNop()).WithSavedKeys(func(p string) string { return saved[p] }).key(StockPexels); k != "saved-p" {
		t.Fatalf("the saved key wins over the env key: %q", k)
	}
	if got := NewStockSearcher("", "u", "", nil, zap.NewNop()).Providers(); len(got) != 1 || got[0] != StockUnsplash {
		t.Fatalf("only Unsplash keyed: %v", got)
	}
	if got := NewStockSearcher("p", "u", "", nil, zap.NewNop()).Providers(); len(got) != 2 || got[0] != StockPexels {
		t.Fatalf("Pexels must come first: %v", got)
	}
	if (&AssetFinder{}).hasStock() || (&AssetFinder{ai: &AIPictureMaker{}}).hasStock() {
		t.Fatal("stock reported without a searcher")
	}
}

// Pexels first; Unsplash fills what Pexels has no fitting photo for; photos that do not show the
// offering are skipped; the credit and licence are kept, with Unsplash's referral links.
func TestFindStockPexelsFirstThenUnsplash(t *testing.T) {
	fs := &fakeStock{
		pexels:   []map[string]any{pexelsPhoto(1, "Shea butter in a glass jar"), pexelsPhoto(2, "A red sports car")},
		unsplash: []map[string]any{unsplashPhoto("a1", "raw shea butter on a wooden spoon", ""), unsplashPhoto("a2", "shea nuts and butter", "")},
	}
	srv := fs.server(t)
	s := testSearcher(srv.URL, "pk", "uk")
	pb := pictureBrief{Name: "Shea butter 250g", Country: "Kenya"}
	got := s.findStock(context.Background(), pb, 3, map[string]bool{})
	if len(got) != 3 || got[0].ID != "pexels:1" || got[1].Provider != StockUnsplash || got[2].ID != "unsplash:a2" {
		t.Fatalf("found %+v", got)
	}
	fs.mu.Lock()
	pa, ua := fs.auth["pexels"], fs.auth["unsplash"]
	fs.mu.Unlock()
	if pa != "pk" || ua != "Client-ID uk" {
		t.Fatalf("auth headers = %q %q", pa, ua)
	}
	p := got[0]
	if p.Photographer != "Amani Otieno" || p.Licence != "Pexels License" || p.LicenceURL == "" || p.PageURL == "" || p.Query == "" {
		t.Fatalf("pexels credit = %+v", p)
	}
	u := got[1]
	if u.Licence != "Unsplash License" || !strings.Contains(u.PhotographerURL, "utm_source=marketflow") || !strings.Contains(u.PageURL, "utm_medium=referral") {
		t.Fatalf("unsplash credit = %+v", u)
	}
	// Photos the brief already keeps are not found again.
	have := map[string]bool{"pexels:1": true, "unsplash:a1": true, "unsplash:a2": true}
	if again := s.findStock(context.Background(), pb, 3, have); len(again) != 0 {
		t.Fatalf("found kept photos again: %+v", again)
	}
}

// A rate limit rests the provider for the time it asks; it is not asked again meanwhile, and the
// next provider is used instead.
func TestStockRateLimitRestsTheProvider(t *testing.T) {
	fs := &fakeStock{limit: true, unsplash: []map[string]any{unsplashPhoto("b1", "shea butter", "")}}
	srv := fs.server(t)
	s := testSearcher(srv.URL, "pk", "uk")
	now := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	s.nowFn = func() time.Time { return now }
	pb := pictureBrief{Name: "Shea butter"}
	if got := s.findStock(context.Background(), pb, 1, map[string]bool{}); len(got) != 1 || got[0].Provider != StockUnsplash {
		t.Fatalf("Unsplash did not stand in: %+v", got)
	}
	hits := fs.pexelsCalls()
	if hits != 1 {
		t.Fatalf("a 429 was retried: %d Pexels calls", hits)
	}
	_ = s.findStock(context.Background(), pb, 1, map[string]bool{})
	if fs.pexelsCalls() != hits {
		t.Fatal("Pexels was asked while resting")
	}
	now = now.Add(61 * time.Second)
	fs.setLimit(false)
	_ = s.findStock(context.Background(), pb, 1, map[string]bool{})
	if fs.pexelsCalls() != hits+1 {
		t.Fatal("Pexels was not asked again after its rest")
	}
	h := http.Header{}
	h.Set("X-Ratelimit-Reset", "1764756000") // 2025-12-03 10:00 UTC, already past
	if retryAfter(h, now) != 0 {
		t.Fatal("a reset time in the past must fall back to the default rest")
	}
}

// Unsplash's download endpoint is called for a used photo; Pexels asks for nothing, and a download
// link to another host is never called.
func TestMarkUsedOnlyForUnsplash(t *testing.T) {
	fs := &fakeStock{}
	srv := fs.server(t)
	s := testSearcher(srv.URL, "pk", "uk")
	ctx := context.Background()
	s.MarkUsed(ctx, StockPhoto{Provider: StockUnsplash, DownloadLocation: srv.URL + "/photos/a1/download"})
	s.MarkUsed(ctx, StockPhoto{Provider: StockPexels, DownloadLocation: srv.URL + "/photos/p/download"})
	s.MarkUsed(ctx, StockPhoto{Provider: StockUnsplash, DownloadLocation: "https://evil.example/photos/a1/download"})
	if d := fs.downloaded(); len(d) != 1 || d[0] != "/photos/a1/download" {
		t.Fatalf("downloads = %v", d)
	}
}

func TestStockQueriesAndFit(t *testing.T) {
	q := stockQueries(pictureBrief{Name: "Forever Kids coding bootcamp promo", Audience: "busy parents", Country: "Kenya"})
	if len(q) != 3 || q[0] != "kids coding bootcamp kenya" || q[1] != "busy parents kenya" || q[2] != "kids coding bootcamp" {
		t.Fatalf("queries = %v", q)
	}
	terms := offeringTerms("Kids coding bootcamp")
	if !stockFits(StockPhoto{Alt: "children at laptops in a classroom"}, terms) || stockFits(StockPhoto{Alt: "a plate of food"}, terms) {
		t.Fatal("fit by description is wrong")
	}
	if !stockFits(StockPhoto{}, terms) {
		t.Fatal("a photo with no description cannot be judged and is kept")
	}
}

// Stock photos kept on the brief come back as tiles labelled "Stock photo" with their credit.
func TestStockCandidatesCarryTheCredit(t *testing.T) {
	reads := pageReads{Stock: []StockPhoto{{ID: "pexels:1", URL: "https://images.pexels.com/1.jpeg", Alt: "shea butter jar", Provider: StockPexels,
		Photographer: "Amani", PhotographerURL: "https://www.pexels.com/@amani", PageURL: "https://www.pexels.com/photo/1",
		Licence: "Pexels License", LicenceURL: "https://www.pexels.com/license/"}}}
	out := assembleFor(nil, reads, nil, defaultAssetRules, func([]string) []string { return nil }, "Shea butter 250g", "")
	if len(out.Candidates) != 1 {
		t.Fatalf("candidates = %+v", out.Candidates)
	}
	c := out.Candidates[0]
	if c.Source != AssetFromStock || c.From != stockLabel || c.StockID != "pexels:1" || c.Credit == nil || c.Credit.Photographer != "Amani" || !c.Fits {
		t.Fatalf("stock tile = %+v", c)
	}
	job := AssetCandidates{AIJob: &AIPictureJob{StockIDs: []string{"pexels:1"}}, Candidates: []AssetCandidate{{StockID: "pexels:1"}}}
	markJobPictures(&job)
	if !job.Candidates[0].Preselected {
		t.Fatal("a stock photo the job found is not ticked")
	}
}

// With stock searching on, a plan or credits refusal no longer stops the request: free stock
// photos are still searched (the finder is reached; its nil database panics here).
func TestGenerateAssetsStockSkipsTheAIGate(t *testing.T) {
	tid := uuid.New()
	s := NewService(nil, zap.NewNop()).
		WithFeatureCheck(func(context.Context, string, string) bool { return false })
	h := NewHandler(s, nil, nil, zap.NewNop())
	h.Assets = &AssetFinder{ai: &AIPictureMaker{stock: NewStockSearcher("pk", "", "", nil, zap.NewNop())}}
	r := chi.NewRouter()
	r.Post("/creative/briefs/{id}/assets/generate", h.GenerateAssets)
	req := httptest.NewRequest(http.MethodPost, "/creative/briefs/"+uuid.NewString()+"/assets/generate", nil)
	req.Header.Set("X-Tenant-ID", tid.String())
	req = req.WithContext(authclient.ContextWithClaims(req.Context(), &authclient.Claims{TenantID: tid.String()}))
	defer func() {
		if recover() == nil {
			t.Fatal("stock was not searched when AI pictures are not in the plan")
		}
	}()
	r.ServeHTTP(httptest.NewRecorder(), req)
}

// The whole job: stock photos first, AI pictures only for what stock leaves, the stock photos kept
// on the brief with their credit and Unsplash told of their use.
func TestGenerateStockFirstThenAI(t *testing.T) {
	for _, aiAllowed := range []bool{true, false} {
		db := openDB(t)
		ctx := context.Background()
		tid := tenantRow(t, db, map[string]any{})
		s := NewService(db, zap.NewNop())
		b := newBrief(t, s, tid) // a poster still needs 3

		fs := &fakeStock{}
		srv := fs.server(t)
		fs.pexels = []map[string]any{pexelsPhoto(7, "shea butter in a jar")}
		fs.unsplash = []map[string]any{unsplashPhoto("u7", "shea butter on a spoon", srv.URL+"/photos/u7/download")}

		var asked picturesCall
		aiCalls := 0
		ai := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			aiCalls++
			_ = json.NewDecoder(r.Body).Decode(&asked)
			var pics []map[string]any
			for i, p := range asked.Prompts {
				pics = append(pics, map[string]any{"index": i, "prompt": p, "jpeg_base64": base64.StdEncoding.EncodeToString([]byte("jpeg"))})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"pictures": pics, "credits_charged": 5 * len(pics)})
		}))
		store := &fakeAIStore{}
		m := NewAIPictureMaker(db, store, nil, ai.URL, "k", zap.NewNop()).WithStock(testSearcher(srv.URL, "pk", "uk"))
		m.spawn = func(fn func()) { fn() }
		f := NewAssetFinder(db, nil, nil, nil, zap.NewNop()).WithAIPictures(m)

		out, err := f.Generate(ctx, tid, b.ID, AINeedPoster, 0, "", aiAllowed)
		ai.Close()
		if err != nil {
			t.Fatal(err)
		}
		got, _ := db.CreativeBrief.Get(ctx, b.ID)
		kept := readStock(got.Metadata)
		if len(kept) != 2 || kept[0].Provider != StockPexels || kept[1].Photographer != "Wanjiru K" || kept[0].AddedAt == "" {
			t.Fatalf("stock kept = %+v", kept)
		}
		if d := fs.downloaded(); len(d) != 1 {
			t.Fatalf("Unsplash downloads = %v", d)
		}
		j := readAIJob(got.Metadata, time.Now())
		if aiAllowed {
			if aiCalls != 1 || len(asked.Prompts) != 1 || j.Made != 1 || j.Stock != 2 || len(j.StockIDs) != 2 || j.Status != AIJobDone {
				t.Fatalf("stock then AI: calls %d prompts %d job %+v", aiCalls, len(asked.Prompts), j)
			}
		} else {
			if aiCalls != 0 || j.Made != 0 || j.Stock != 2 || j.Status != AIJobDone || !strings.Contains(j.Note, "plan") {
				t.Fatalf("stock only: calls %d job %+v", aiCalls, j)
			}
		}
		if got.Metadata["brand"] == nil {
			t.Fatal("keeping stock photos dropped the brief's other metadata")
		}
		stockTiles := 0
		for _, c := range out.Candidates {
			if c.Source == AssetFromStock && c.Credit != nil && c.Preselected {
				stockTiles++
			}
		}
		if stockTiles != 2 || !out.CanFindStock {
			t.Fatalf("stock tiles ticked = %d, can_find_stock %v", stockTiles, out.CanFindStock)
		}
	}
}
