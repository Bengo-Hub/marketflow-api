package todayprompts

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/platform/subscriptions"
)

func TestPlanForTiers(t *testing.T) {
	cfg := ReadConfig(nil)
	ents := func(n int) *subscriptions.Entitlements {
		return &subscriptions.Entitlements{Status: "ACTIVE", Limits: map[string]int{LimitKey: n}}
	}
	cases := []struct {
		name     string
		e        *subscriptions.Entitlements
		platform bool
		cfg      Config
		want     Plan
	}{
		{"starter", ents(1), false, cfg, Plan{Count: 1}},
		{"lite", ents(3), false, cfg, Plan{Count: 3}},
		{"unlimited", ents(-1), false, cfg, Plan{Count: 5}},
		{"older catalogue", &subscriptions.Entitlements{}, false, cfg, Plan{Count: 3}},
		{"no plan service", nil, false, cfg, Plan{Count: 3}},
		{"platform never blocked", ents(0), true, cfg, Plan{Count: 5, Stories: 2, Platform: true}},
		{"story ideas in the plan", &subscriptions.Entitlements{Features: []string{"marketflow_story_ideas"}, Limits: map[string]int{LimitKey: 3}}, false, cfg, Plan{Count: 3, Stories: 2}},
		{"story ideas switched off", &subscriptions.Entitlements{Features: []string{"marketflow_story_ideas"}, Limits: map[string]int{LimitKey: 3}}, false, Config{StoryCount: 0}, Plan{Count: 3}},
		{"no ideas, no stories", &subscriptions.Entitlements{Features: []string{"marketflow_story_ideas"}, Limits: map[string]int{LimitKey: 0}}, false, cfg, Plan{}},
		{"config lowers", ents(5), false, Config{Count: 2}, Plan{Count: 2}},
		{"config never raises", ents(1), false, Config{Count: 4}, Plan{Count: 1}},
		{"demo is seeds only", &subscriptions.Entitlements{IsDemoBypass: true, Exempt: true, Limits: map[string]int{LimitKey: 1}}, false, cfg, Plan{Count: 1, Demo: true}},
	}
	for _, c := range cases {
		if got := PlanFor(c.e, c.platform, c.cfg); got != c.want {
			t.Errorf("%s: got %+v, want %+v", c.name, got, c.want)
		}
	}
}

func TestReadConfig(t *testing.T) {
	c := ReadConfig(map[string]any{"enabled": false, "time": "07:15", "model_class": "premium", "free_model_class": "bogus", "regen_max": 3.0, "count": 9.0})
	if c.Enabled || c.Time != 7*time.Hour+15*time.Minute || c.ModelClass != "premium" || c.FreeModelClass != "nano" || c.RegenMax != 3 || c.Count != 0 {
		t.Errorf("config = %+v", c)
	}
	if d := ReadConfig(nil); !d.Enabled || d.Time != 5*time.Hour+30*time.Minute || d.RegenMax != 2 {
		t.Errorf("defaults = %+v", d)
	}
}

func TestSeedsBySetAndSeason(t *testing.T) {
	platform := &ent.Tenant{Slug: "codevertex", BusinessType: "saas"}
	dec := Seeds(platform, "codevertex", time.December)
	if len(dec) < 3 || !strings.Contains(dec[0].Prompt, "Digitika Hub") {
		t.Fatalf("platform December seeds = %+v", dec)
	}
	if got := withoutStories(Seeds(platform, "codevertex", time.March)); len(got) != 0 {
		t.Errorf("holiday seeds shown in March: %+v", got)
	}
	fbo := &ent.Tenant{Slug: "254200048131", Name: "Effy Onanda", BusinessType: "flp"}
	flp := Seeds(fbo, "codevertex", time.December)
	if len(flp) < 3 {
		t.Fatalf("FLP seeds = %d", len(flp))
	}
	for _, p := range flp {
		if strings.Contains(p.Prompt, "{{business}}") || p.Months != nil {
			t.Errorf("seed not filled: %+v", p)
		}
		if len([]rune(p.Prompt)) > 600 {
			t.Errorf("seed longer than the Studio box: %d", len([]rune(p.Prompt)))
		}
	}
	if !strings.Contains(flp[0].Prompt, "Effy Onanda") {
		t.Errorf("distributor name missing: %s", flp[0].Prompt)
	}
	hadia := Seeds(&ent.Tenant{Slug: "hadia", BusinessType: "generic"}, "codevertex", time.December)
	if len(hadia) < 3 || !strings.Contains(hadia[0].Prompt, "Hadia") {
		t.Errorf("hadia seeds = %+v", hadia)
	}
	if g := withoutStories(Seeds(&ent.Tenant{Slug: "shop", BusinessType: "generic"}, "codevertex", time.June)); len(g) != 1 {
		t.Errorf("generic evergreen seeds in June = %d", len(g))
	}
}

// Seeded story ideas (owner, 2026-12-24): every seed set has one, shown while the day's set is
// written and only to a plan with story ideas; a distributor's copy carries its own name in the
// whole form, and the shared seeds are never written to.
func TestStorySeedsFollowThePlanAndAreFilledInCopies(t *testing.T) {
	for _, slug := range []string{"codevertex", "hadia", "shop"} {
		seeds := Seeds(&ent.Tenant{Slug: slug, BusinessType: "generic"}, "codevertex", time.June)
		if got := limitItems(seeds, Plan{Count: 3, Stories: 2}); len(got) == len(withoutStories(got)) {
			t.Errorf("%s: no story seed for a plan with story ideas: %+v", slug, got)
		}
		if got := limitItems(seeds, Plan{Count: 3}); len(got) != len(withoutStories(got)) {
			t.Errorf("%s: a plan without story ideas sees a story seed", slug)
		}
	}
	a := Seeds(&ent.Tenant{Slug: "254200048131", Name: "Effy Onanda", BusinessType: "flp"}, "codevertex", time.June)
	b := Seeds(&ent.Tenant{Slug: "254200048132", Name: "Jane Wairimu", BusinessType: "flp"}, "codevertex", time.June)
	story := func(list []Prompt) *StoryIdea {
		for _, p := range list {
			if p.Format == FormatStory {
				return p.Story
			}
		}
		return nil
	}
	sa, sb := story(a), story(b)
	if sa == nil || sb == nil {
		t.Fatal("no Forever story seed")
	}
	text := func(s *StoryIdea) string {
		all := []string{s.Premise, s.CTA}
		all = append(all, s.Beats...)
		for _, c := range s.Cast {
			all = append(all, c.Role, c.Look)
		}
		return strings.Join(all, "\n")
	}
	if !strings.Contains(text(sa), "Effy Onanda") || strings.Contains(text(sa), "{{business}}") || strings.Contains(text(sb), "Effy Onanda") {
		t.Errorf("story seed not filled per distributor:\n%s\n---\n%s", text(sa), text(sb))
	}
	for _, p := range seedSets["flp"] {
		if p.Story != nil && !strings.Contains(p.Story.CTA, "{{business}}") {
			t.Errorf("the shared seed was written to: %+v", p.Story)
		}
	}
}

// The shared Forever set asks for story ideas once, at the platform's count, and each
// distributor sees them only with story ideas in its plan.
func TestSharedSetAsksForStoryIdeas(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	var asked map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&asked)
		_, _ = w.Write([]byte(`{"prompts":[{"title":"Video idea","format":"video","offering":"Forever Aloe Vera Gel","prompt":"Make a video for {{business}}"},
			{"title":"Calm mornings","format":"story","offering":"Forever Aloe Vera Gel","prompt":"A friend from {{business}} helps",
			 "story":{"premise":"A friend from {{business}} helps","genre":"inspiring","episodes":3,"cta":"Order from {{business}}",
			 "cast":[{"name":"Wanjiru","role":"the customer","voice":"female"}],"beats":["one","two","three"]}}]}`))
	}))
	defer srv.Close()
	s := New(nil, rdb, nil, nil, srv.URL, "test-key", "", zap.NewNop())
	s.claim = func(context.Context, string, time.Duration) bool { return true }
	fbo := &ent.Tenant{ID: uuid.New(), Slug: "254200048131", Name: "Effy Onanda", BusinessType: "flp"}
	items, err := s.shared(context.Background(), fbo, ReadConfig(nil), "2026-12-24")
	if err != nil {
		t.Fatal(err)
	}
	if asked["shared"] != true || asked["story_count"] != float64(defaultStoryCount) {
		t.Errorf("shared request = %+v", asked)
	}
	// Names alone let the writer guess what is sold ("Kids Chewables" once became a kids course).
	offers, _ := asked["offerings"].([]any)
	if len(offers) == 0 {
		t.Fatal("the shared request names no products")
	}
	for _, e := range offers {
		o, _ := e.(map[string]any)
		if d, _ := o["description"].(string); strings.TrimSpace(d) == "" {
			t.Errorf("product sent without saying what it is: %v", o)
		}
	}
	filled := Fill(items, fbo)
	if got := limitItems(filled, Plan{Count: 3, Stories: 2}); len(got) != 2 || got[1].Story == nil || got[1].Story.CTA != "Order from Effy Onanda" {
		t.Errorf("Growth distributor sees %+v", got)
	}
	if got := limitItems(filled, Plan{Count: 3}); len(got) != 1 {
		t.Errorf("a distributor without story ideas sees %d items", len(got))
	}
}

// A shared idea never brings back a play this distributor turned off or lost with.
func TestSharedIdeasLeaveOutClosedPlays(t *testing.T) {
	list := []Prompt{{Title: "Off", Play: "question.pain"}, {Title: "Lost", Play: "story.outcome"}, {Title: "Free"}, {Title: "Open", Play: "problem.pain"}}
	fbo := &ent.Tenant{BusinessType: "flp", Metadata: map[string]any{"plays": []any{
		map[string]any{"id": "question.pain", "status": "retired", "by_owner": true},
		map[string]any{"id": "story.outcome", "status": "lost"},
		map[string]any{"id": "problem.pain", "status": "running"}}}}
	if got := withoutClosedPlays(list, fbo); len(got) != 2 || got[0].Title != "Free" || got[1].Title != "Open" {
		t.Fatalf("got %+v", got)
	}
	if got := withoutClosedPlays(list[:2], fbo); len(got) != 2 {
		t.Fatalf("a day without ideas: %+v", got)
	}
	if got := withoutClosedPlays(list, &ent.Tenant{}); len(got) != 4 {
		t.Fatalf("no plays of its own: %+v", got)
	}
}

func TestSeedsUseTheBusinessesOwnTown(t *testing.T) {
	kisumu := &ent.Tenant{Slug: "codevertex", BusinessType: "saas", Metadata: map[string]any{"business_city": "Kisumu"}}
	got := Seeds(kisumu, "codevertex", time.December)
	if !strings.Contains(got[0].Prompt, "parents in Kisumu") || !strings.Contains(got[0].Audience, "in Kisumu") {
		t.Errorf("town not filled: %+v", got[0])
	}
	none := Seeds(&ent.Tenant{Slug: "codevertex", BusinessType: "saas"}, "codevertex", time.December)
	if strings.Contains(none[0].Prompt, "{{place}}") || strings.Contains(none[0].Prompt, " in .") || !strings.Contains(none[0].Prompt, "Speak to parents.") {
		t.Errorf("no town should leave the phrase out: %s", none[0].Prompt)
	}
	for set, list := range seedSets {
		for _, p := range list {
			for _, town := range []string{"Nairobi", "Kisumu", "Mombasa", "Nakuru", "Eldoret"} {
				if strings.Contains(p.Prompt+p.Audience+p.Title, town) {
					t.Errorf("%s seed %q names %s; use {{place}}", set, p.Title, town)
				}
			}
		}
	}
}

func TestEverySeedFitsAndIsHonest(t *testing.T) {
	for set, list := range seedSets {
		for _, p := range list {
			if len([]rune(p.Prompt)) > 600 || len([]rune(p.Title)) > 60 || (p.Format != "video" && p.Format != "poster" && p.Format != FormatStory) {
				t.Errorf("%s seed %q breaks a limit", set, p.Title)
			}
			low := strings.ToLower(p.Prompt)
			if s := p.Story; p.Format == FormatStory {
				// The Story series form's limits (creative.StorySeriesInput and the ai's story ideas).
				if s == nil || len([]rune(s.Premise)) < 40 || len([]rune(s.Premise)) > 600 || s.Episodes < 3 || s.Episodes > 8 ||
					len(s.Beats) != s.Episodes || len(s.Cast) < 1 || len(s.Cast) > 4 || s.CTA == "" {
					t.Errorf("%s story seed %q breaks the form's limits: %+v", set, p.Title, s)
					continue
				}
				low += "\n" + strings.ToLower(s.CTA+"\n"+strings.Join(s.Beats, "\n"))
				for _, c := range s.Cast {
					if c.Name == "" || (c.Voice != "female" && c.Voice != "male") {
						t.Errorf("%s story seed %q has a cast member without a name or voice", set, p.Title)
					}
					low += "\n" + strings.ToLower(c.Role+" "+c.Look)
				}
			}
			for _, bad := range []string{"cures", "heals", "guaranteed", "—", "best in", "#", "% off"} {
				if strings.Contains(low, bad) {
					t.Errorf("%s seed %q says %q", set, p.Title, bad)
				}
			}
		}
	}
}

func TestStoryIdeasFollowThePlan(t *testing.T) {
	story := Prompt{Title: "The shop that never closes", Format: FormatStory, Offering: "POS System", Prompt: "A shop owner",
		Story: &StoryIdea{Premise: "A shop owner", Genre: "drama", Episodes: 4}}
	list := []Prompt{{Title: "a", Format: "video"}, story, {Title: "b", Format: "poster"}, {Title: "c", Format: "video"},
		{Title: "broken story", Format: FormatStory}, story}
	got := limitItems(list, Plan{Count: 2, Stories: 1})
	if len(got) != 3 || got[0].Title != "a" || got[1].Format != FormatStory || got[2].Title != "b" {
		t.Errorf("limited = %+v", got)
	}
	if got := limitItems(list, Plan{Count: 5}); len(got) != 3 {
		t.Errorf("a plan without story ideas still sees %d items", len(got))
	}
	if got := withoutStories(list); len(got) != 3 {
		t.Errorf("without stories = %+v", got)
	}
	if c := ReadConfig(map[string]any{"story_count": 0.0}); c.StoryCount != 0 {
		t.Errorf("story_count 0 should switch them off: %+v", c)
	}
	if c := ReadConfig(map[string]any{"story_count": 9.0}); c.StoryCount != defaultStoryCount {
		t.Errorf("story_count out of range should keep the default: %+v", c)
	}
}

func TestWriteAsksForStoryIdeasAndReadsThem(t *testing.T) {
	var asked map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = nil
		_ = json.NewDecoder(r.Body).Decode(&asked)
		_, _ = w.Write([]byte(`{"prompts":[{"title":"Video idea","format":"video","offering":"POS System","prompt":"Make a video"},
			{"title":"The shop that never closes","format":"story","offering":"POS System","prompt":"A Kisumu shop owner keeps losing sales",
			 "story":{"premise":"A Kisumu shop owner keeps losing sales","genre":"drama","episodes":4,"cta":"Book a demo",
			 "cast":[{"name":"Achieng","role":"the shop owner","look":"woman in her forties","voice":"female"}],
			 "beats":["The internet drops in the rush"]}}]}`))
	}))
	defer srv.Close()
	s := New(nil, nil, nil, nil, srv.URL, "test-key", "", zap.NewNop())
	tenant := &ent.Tenant{ID: uuid.New(), BusinessType: "saas"}
	items, err := s.write(context.Background(), tenant, ReadConfig(nil), Plan{Count: 3, Stories: 2}, "2026-12-05")
	if err != nil {
		t.Fatal(err)
	}
	if asked["story_count"] != 2.0 || asked["count"] != 3.0 {
		t.Errorf("request = %+v", asked)
	}
	if len(items) != 2 || items[1].Story == nil || items[1].Story.Cast[0].Voice != "female" || items[1].Story.Beats[0] == "" {
		t.Errorf("story idea not read: %+v", items)
	}
	if _, err := s.write(context.Background(), tenant, ReadConfig(nil), Plan{Count: 3}, "2026-12-05"); err != nil {
		t.Fatal(err)
	}
	if _, ok := asked["story_count"]; ok {
		t.Errorf("a plan without story ideas asked for them: %+v", asked)
	}
}
