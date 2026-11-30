package marketingos

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/modules/tenant/metastore"
)

func researchMeta() map[string]any {
	return map[string]any{
		CompetitorScanKey: map[string]any{"competitors": []any{
			map[string]any{"query": "Rival", "winners": []any{
				map[string]any{"advertiser": "Rival Bakers", "format": "VIDEO", "total_days_shown": 120.0, "still_running": true,
					"tags": map[string]any{"hook_type": "question", "angle": "pain", "offer_type": "free_delivery"}},
				map[string]any{"advertiser": "Rival Bakers", "format": "video", "total_days_shown": 40.0},
				map[string]any{"advertiser": "Other", "format": "image", "total_days_shown": 10.0},
			}},
		}},
		MarketSuggestionsKey: map[string]any{"query": "Cakes in Nakuru", "status": "ready", "at": "2026-11-01T00:00:00Z",
			"themes": []any{
				map[string]any{"key": "slow_service", "description": "slow delivery, long waits or late orders", "count": 5, "example": "waited two hours"},
				map[string]any{"key": "other", "description": "anything else", "count": 9},
				map[string]any{"key": "price_value", "description": "too expensive, hidden charges or poor value", "count": 2},
			}},
	}
}

// Facts carry shapes, fixed labels and theme descriptions only: no advertiser, no review words.
func TestResearchFactsHoldNoCompetitorWords(t *testing.T) {
	facts := ResearchFacts(researchMeta())
	keys := map[string]string{}
	for _, f := range facts {
		keys[f.Key] = f.Text
		for _, bad := range []string{"Rival", "Other", "waited two hours", "anything else"} {
			if strings.Contains(f.Text, bad) {
				t.Fatalf("fact %q holds %q", f.Text, bad)
			}
		}
	}
	if !strings.Contains(keys["format"], "video") || !strings.Contains(keys["run_length"], "over three months and some are still running") {
		t.Fatalf("shape facts: %v", keys)
	}
	if !strings.Contains(keys["offer"], "free delivery") || keys["complaint:slow_service"] == "" || keys["complaint:price_value"] == "" {
		t.Fatalf("tags and themes: %v", keys)
	}
	if _, ok := keys["complaint:other"]; ok {
		t.Fatal("the catch-all theme is no fact")
	}
	// Same market, same words: the second build is identical.
	if factsHash(facts) != factsHash(ResearchFacts(researchMeta())) {
		t.Fatal("facts are not stable")
	}
}

func TestNormFact(t *testing.T) {
	if NormFact("  Most ads -- are VIDEO ads! ") != "most ads are video ads" {
		t.Fatalf("got %q", NormFact("  Most ads -- are VIDEO ads! "))
	}
}

func TestMergeByKeyDedupes(t *testing.T) {
	earlier := json.RawMessage(`[{"name":"Cake Hub"},{"name":"Old Bakery"}]`)
	fresh := json.RawMessage(`[{"name":"cake hub","rating":4.1},{"name":"New Place"}]`)
	var got []map[string]any
	_ = json.Unmarshal(mergeByKey(earlier, fresh, "name", 8), &got)
	if len(got) != 3 || got[0]["name"] != "cake hub" || got[2]["name"] != "Old Bakery" {
		t.Fatalf("places: %v", got)
	}
	var themes []map[string]any
	_ = json.Unmarshal(mergeByKey(json.RawMessage(`[{"key":"quality"}]`), json.RawMessage(`[{"key":"slow_service"},{"key":"slow_service"}]`), "key", 0), &themes)
	if len(themes) != 1 {
		t.Fatalf("themes are this report's, once each: %v", themes)
	}
}

// fakeResearchAI answers the meaning check and the suggestions; nil fields mean no model.
type fakeResearchAI struct {
	newFacts func(existing, candidates []string) ([]int, bool)
	suggest  func(facts, earlier []string, max int) ([]BrandSuggestion, bool)
	calls    int
}

func (f *fakeResearchAI) NewFacts(_ context.Context, _ uuid.UUID, existing, candidates []string) ([]int, bool) {
	f.calls++
	if f.newFacts == nil {
		return nil, false
	}
	return f.newFacts(existing, candidates)
}

func (f *fakeResearchAI) SuggestBrand(_ context.Context, _ uuid.UUID, _ map[string]any, facts, earlier []string, max int) ([]BrandSuggestion, bool) {
	if f.suggest == nil {
		return nil, false
	}
	return f.suggest(facts, earlier, max)
}

// The entry is written once, an unchanged week writes nothing, and a changed finding replaces its
// slot. With no model the text check alone decides.
func TestResearchFeedKnowledgeEntry(t *testing.T) {
	db := openDB(t)
	ctx := context.Background()
	tid := seedTenant(t, db)
	meta := researchMeta()
	meta[MarketSuggestionsKey].(map[string]any)["at"] = time.Now().UTC().Format(time.RFC3339)
	if err := metastore.SetKeys(ctx, db, tid, meta); err != nil {
		t.Fatal(err)
	}
	ai := &fakeResearchAI{}
	feed := NewResearchFeed(db, ai, nil, zap.NewNop())
	feed.Run(ctx, tid)
	row, err := db.KnowledgeBaseEntry.Get(ctx, ResearchEntryID(tid))
	if err != nil {
		t.Fatalf("entry: %v", err)
	}
	if row.Title != ResearchEntryTitle || row.Embedded || row.Metadata["source"] != ResearchSource || !strings.Contains(row.Content, "free delivery") {
		t.Fatalf("entry %+v", row)
	}
	// Unchanged week: nothing written, and no model asked (the text check found nothing new).
	ai.calls = 0
	db.KnowledgeBaseEntry.UpdateOneID(row.ID).SetEmbedded(true).ExecX(ctx)
	feed.Run(ctx, tid)
	row = db.KnowledgeBaseEntry.GetX(ctx, ResearchEntryID(tid))
	if !row.Embedded || ai.calls != 0 {
		t.Fatalf("an unchanged week wrote the entry (embedded %v, calls %d)", row.Embedded, ai.calls)
	}
	// The commonest offer changed: the model says it is new; the old line is replaced.
	tenant := db.Tenant.GetX(ctx, tid)
	scan := tenant.Metadata[CompetitorScanKey].(map[string]any)
	w := scan["competitors"].([]any)[0].(map[string]any)["winners"].([]any)[0].(map[string]any)
	w["tags"].(map[string]any)["offer_type"] = "discount"
	if err := metastore.SetKeys(ctx, db, tid, map[string]any{CompetitorScanKey: scan}); err != nil {
		t.Fatal(err)
	}
	ai.newFacts = func(existing, candidates []string) ([]int, bool) {
		if len(candidates) != 1 || !strings.Contains(candidates[0], "discount") {
			t.Fatalf("only the changed fact is asked about: %v", candidates)
		}
		return []int{0}, true
	}
	feed.Run(ctx, tid)
	row = db.KnowledgeBaseEntry.GetX(ctx, ResearchEntryID(tid))
	if row.Embedded || !strings.Contains(row.Content, "discount") || strings.Contains(row.Content, "free delivery") {
		t.Fatalf("slot replaced and re-embedded: %q", row.Content)
	}
	// The model calls a rephrased candidate a repeat: nothing is written.
	db.KnowledgeBaseEntry.UpdateOneID(row.ID).SetEmbedded(true).ExecX(ctx)
	w["tags"].(map[string]any)["offer_type"] = "bundle"
	_ = metastore.SetKeys(ctx, db, tid, map[string]any{CompetitorScanKey: scan})
	ai.newFacts = func(_, _ []string) ([]int, bool) { return []int{}, true }
	feed.Run(ctx, tid)
	if row = db.KnowledgeBaseEntry.GetX(ctx, ResearchEntryID(tid)); !row.Embedded {
		t.Fatal("a fact the model called a repeat was written")
	}
}

// Suggestions are deduped against the brand context and earlier ones, bounded, and approved
// through the brand context save; a dismissed one never comes back.
func TestBrandSuggestionsFlow(t *testing.T) {
	db := openDB(t)
	ctx := context.Background()
	tid := seedTenant(t, db)
	meta := researchMeta()
	meta[MarketSuggestionsKey].(map[string]any)["at"] = time.Now().UTC().Format(time.RFC3339)
	meta[MetadataKey] = map[string]any{"positioning": "Cakes in Nakuru", "offers": []any{"Free delivery in town"}}
	if err := metastore.SetKeys(ctx, db, tid, meta); err != nil {
		t.Fatal(err)
	}
	ai := &fakeResearchAI{
		newFacts: func(_, candidates []string) ([]int, bool) {
			out := []int{}
			for i := range candidates {
				out = append(out, i)
			}
			return out, true
		},
		suggest: func(_, _ []string, max int) ([]BrandSuggestion, bool) {
			if max != defaultSuggestionsMax {
				t.Fatalf("room %d", max)
			}
			return []BrandSuggestion{
				{Field: "offers", Text: "free delivery in town!"}, // already in the brand context
				{Field: "objections", Text: "Worried about late orders? We confirm a delivery time.", Reason: "complaints"},
				{Field: "proof", Text: "Show photos of delivered cakes"},
				{Field: "proof", Text: "Show photos of delivered cakes."}, // repeat
				{Field: "voice", Text: "Be fun"},                          // not a suggestion field
			}, true
		},
	}
	feed := NewResearchFeed(db, ai, nil, zap.NewNop())
	feed.Run(ctx, tid)
	svc := NewService(db, nil, zap.NewNop())
	open := readBrandSuggestions(db.Tenant.GetX(ctx, tid).Metadata).open()
	if len(open) != 2 || open[0].Field != "objections" || open[0].Source != ResearchSource || open[0].At == "" {
		t.Fatalf("open: %+v", open)
	}
	// Same facts next week: not asked again.
	ai.suggest = func(_, _ []string, _ int) ([]BrandSuggestion, bool) {
		t.Fatal("asked again for the same facts")
		return nil, false
	}
	feed.Run(ctx, tid)

	bc, err := svc.ResolveBrandSuggestion(ctx, tid, open[0].ID, true)
	if err != nil || len(bc.Objections) != 1 || bc.Offers[0] != "Free delivery in town" {
		t.Fatalf("approve: %+v %v", bc, err)
	}
	if _, err := svc.ResolveBrandSuggestion(ctx, tid, open[0].ID, true); err != errSuggestionMissing {
		t.Fatalf("approved twice: %v", err)
	}
	if _, err := svc.ResolveBrandSuggestion(ctx, tid, open[1].ID, false); err != nil {
		t.Fatal(err)
	}
	if got := readBrandSuggestions(db.Tenant.GetX(ctx, tid).Metadata); len(got.open()) != 0 || len(got.Items) != 2 {
		t.Fatalf("closed kept for dedupe: %+v", got)
	}
	// A screen that sends no objections keeps them.
	saved, err := svc.SaveBrandContext(ctx, tid, BrandContext{Positioning: "Cakes in Nakuru"})
	if err != nil || len(saved.Objections) != 1 {
		t.Fatalf("objections kept: %+v %v", saved, err)
	}
}

// The complaint report is refreshed when older than a week, merged without repeats; a refusal
// keeps the stored report.
func TestResearchFeedRefreshesComplaints(t *testing.T) {
	db := openDB(t)
	ctx := context.Background()
	tid := seedTenant(t, db)
	_ = metastore.SetKeys(ctx, db, tid, researchMeta()) // report dated 2026-11-01
	status := http.StatusPaymentRequired
	calls := 0
	finder := func(_ context.Context, _ uuid.UUID, query, _ string) (int, []byte, error) {
		calls++
		if query != "Cakes in Nakuru" {
			t.Fatalf("query %q", query)
		}
		return status, []byte(`{"themes":[{"key":"quality","description":"poor product or service quality, wrong or damaged items","count":3},{"key":"quality","count":1}],"places":[{"name":"Cake Hub"}]}`), nil
	}
	feed := NewResearchFeed(db, nil, finder, zap.NewNop())
	feed.now = func() time.Time { return time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC) }
	if err := feed.refreshComplaints(ctx, tid); err != nil || calls != 1 {
		t.Fatalf("refused: %v calls %d", err, calls)
	}
	if ms := readMarketSuggestions(db.Tenant.GetX(ctx, tid).Metadata); ms.At != "2026-11-01T00:00:00Z" {
		t.Fatalf("a refusal keeps the report: %+v", ms)
	}
	status = http.StatusOK
	if err := feed.refreshComplaints(ctx, tid); err != nil {
		t.Fatal(err)
	}
	ms := readMarketSuggestions(db.Tenant.GetX(ctx, tid).Metadata)
	var themes []map[string]any
	_ = json.Unmarshal(ms.Themes, &themes)
	if ms.Status != "ready" || !strings.HasPrefix(ms.At, "2026-11-30") || len(themes) != 1 || themes[0]["key"] != "quality" {
		t.Fatalf("refreshed: %+v %v", ms, themes)
	}
	if err := feed.refreshComplaints(ctx, tid); err != nil || calls != 2 {
		t.Fatalf("a fresh report is not asked again: calls %d", calls)
	}
}

// One retry after a 5xx, none after a 4xx, and an unchecked answer is no answer.
func TestResearchClientRetriesOnce(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.Header.Get("X-API-Key") != "k" || r.URL.Path != "/api/v1/internal/adintel/new-facts" {
			t.Fatalf("path %s", r.URL.Path)
		}
		if calls == 1 {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		_, _ = w.Write([]byte(`{"new":[1],"checked":true}`))
	}))
	defer srv.Close()
	c := NewResearchAI(srv.URL, "k").(*researchClient)
	c.sleep = func(time.Duration) {}
	keep, ok := c.NewFacts(context.Background(), uuid.New(), nil, []string{"a", "b"})
	if !ok || len(keep) != 1 || keep[0] != 1 || calls != 2 {
		t.Fatalf("keep %v ok %v calls %d", keep, ok, calls)
	}
	calls = 10 // every later answer is checked:false
	srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		_, _ = w.Write([]byte(`{"suggestions":[],"checked":false}`))
	})
	if _, ok := c.SuggestBrand(context.Background(), uuid.New(), nil, []string{"x"}, nil, 3); ok || calls != 11 {
		t.Fatalf("unchecked counted as an answer or retried: calls %d", calls)
	}
	if NewResearchAI("", "k") != nil {
		t.Fatal("no marketflow-ai, no client")
	}
}
