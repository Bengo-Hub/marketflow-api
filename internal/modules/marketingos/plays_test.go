package marketingos

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/modules/learning"
)

var playNow = time.Date(2026, 12, 29, 0, 0, 0, 0, time.UTC)

// Two competitors run the same shape, one another shape; a winner whose labels say nothing and an
// unrelated one make no play.
const playMeta = `{
	"competitor_scan": {"scanned_at": "2026-12-28T04:47:30Z", "competitors": [
		{"query": "Zed Shop", "winners": [
			{"ad_creative_id": "1", "advertiser": "Zed Shop", "format": "video", "total_days_shown": 80, "still_running": true, "score": 160, "tags": {"relevance": "related", "hook_type": "question", "angle": "pain", "offer_type": "discount"}},
			{"ad_creative_id": "2", "advertiser": "Zed Shop", "format": "image", "total_days_shown": 30, "score": 30, "tags": {"hook_type": "story", "angle": "outcome", "offer_type": "no_offer"}},
			{"ad_creative_id": "3", "advertiser": "Zed Shop", "format": "image", "total_days_shown": 300, "score": 300, "tags": {"hook_type": "other", "angle": "other"}}]},
		{"query": "Yam Ltd", "winners": [
			{"ad_creative_id": "4", "advertiser": "Yam Ltd", "format": "video", "total_days_shown": 40, "score": 40, "tags": {"hook_type": "question", "angle": "pain", "offer_type": "discount"}},
			{"ad_creative_id": "5", "advertiser": "Yam Ltd", "format": "video", "total_days_shown": 500, "score": 900, "tags": {"relevance": "unrelated", "hook_type": "bold_claim", "angle": "urgency"}}]}]},
	"market_suggestions": {"status": "ready", "themes": [
		{"key": "slow service", "description": "slow service", "count": 9},
		{"key": "hidden_costs", "description": "costs that come up later", "count": 5},
		{"key": "rude_staff", "description": "unfriendly staff", "count": 2}]}}`

func TestBuildPlaysFromTheResearch(t *testing.T) {
	plays := BuildPlays(nil, scanMeta(t, playMeta), playNow)
	var ids []string
	for _, p := range plays {
		ids = append(ids, p.ID)
		if p.Status != PlayProposed || p.Better == "" || p.Hypothesis == "" || p.Measure == "" || p.CreatedAt == "" {
			t.Errorf("incomplete play: %+v", p)
		}
		if all := p.Works + p.Proof + p.Gap + p.Better; strings.Contains(all, "Zed") || strings.Contains(all, "Yam") {
			t.Errorf("a competitor's name reached a play: %s", all)
		}
	}
	if got := strings.Join(ids, " "); got != "question.pain.discount story.outcome fix.rude_staff" {
		t.Fatalf("plays: %s", got)
	}
	p := plays[0]
	if p.Format != "video" || p.Proof != "2 ads of 2 competitors, the longest ran 80 days and one is still running." ||
		p.Complaint != "slow_service" || !strings.Contains(p.Better, "slow service") {
		t.Fatalf("best play: %+v", p)
	}
	if p.Works != "Competitor ads that open with a question to the viewer and promise relief from a problem with a lower price keep running." {
		t.Fatalf("what works: %s", p.Works)
	}
	if len(BuildPlays(nil, map[string]any{}, playNow)) != 0 {
		t.Fatal("no research, no plays")
	}
}

func TestBuildPlaysKeepsVerdictsAndRestsLostOnes(t *testing.T) {
	meta := scanMeta(t, playMeta)
	plays := BuildPlays(nil, meta, playNow)
	set := func(id string, change func(*Play)) {
		for i := range plays {
			if plays[i].ID == id {
				change(&plays[i])
			}
		}
	}
	find := func(list []Play, id string) *Play {
		for i := range list {
			if list[i].ID == id {
				return &list[i]
			}
		}
		return nil
	}
	set("question.pain.discount", func(p *Play) {
		p.Status, p.ClosedAt, p.Uses, p.Results = PlayLost, playNow.Format(time.RFC3339), 4, "x"
	})
	set("story.outcome", func(p *Play) { p.Status, p.ClosedAt, p.ByOwner = PlayRetired, playNow.Format(time.RFC3339), true })

	week := BuildPlays(plays, meta, playNow.AddDate(0, 0, 7))
	if find(week, "question.pain.discount").Status != PlayLost || len(week) != 3 {
		t.Fatalf("a lost play rests: %+v", week)
	}
	later := BuildPlays(plays, meta, playNow.AddDate(0, 0, 91))
	if p := find(later, "question.pain.discount"); p.Status != PlayProposed || p.Uses != 0 || p.Results != "" || !strings.HasPrefix(p.CreatedAt, "2027-03-30") {
		t.Fatalf("after its rest it gets one more, fresh try: %+v", p)
	}
	if find(later, "story.outcome").Status != PlayRetired {
		t.Fatal("what the owner turned off never comes back by itself")
	}
	// Nobody runs it any more and nothing was made with it.
	gone := BuildPlays(BuildPlays(nil, meta, playNow), map[string]any{}, playNow.AddDate(0, 0, 61))
	for _, p := range gone {
		if p.Status != PlayRetired {
			t.Fatalf("an unseen, unused play retires: %+v", p)
		}
	}
}

func TestPlaySignalsForTheWriters(t *testing.T) {
	plays := BuildPlays(nil, scanMeta(t, playMeta), playNow)
	plays[1].Status, plays[1].Results = PlayWon, "5 leads and messages for KES 40 each. Our other ads pay KES 90."
	plays[2].Status = PlayLost
	got := marketSignals(map[string]any{PlaysKey: plays}).Plays
	if len(got) != 2 || got[0].ID != "story.outcome" || !got[0].Won || !strings.Contains(got[0].Text, "KES 40 each") || got[1].Won {
		t.Fatalf("won first, lost ones out: %+v", got)
	}
}

func ad(play string, made time.Time, c learning.CreativeInsights) learning.AdResult {
	c.Currency = "KES"
	if c.Impressions > 0 {
		c.CTR, c.View3sRate = float64(c.Clicks)/float64(c.Impressions), float64(c.Views3s)/float64(c.Impressions)
	}
	return learning.AdResult{VersionID: uuid.New(), Platform: "meta", Play: play, CreatedAt: made, CreativeInsights: c}
}

func TestJudgePlaysByAds(t *testing.T) {
	made, before := playNow.AddDate(0, 0, 1), playNow.AddDate(0, 0, -10)
	usual := ad("", before, learning.CreativeInsights{Impressions: 10000, Clicks: 200, Views3s: 2000, Results: 10, Spend: 1000}) // KES 100 each
	for name, c := range map[string]struct {
		ours   learning.CreativeInsights
		made   time.Time
		status string
	}{
		"cheaper leads win":           {learning.CreativeInsights{Impressions: 3000, Results: 6, Spend: 300}, made, PlayWon},
		"dearer leads lose":           {learning.CreativeInsights{Impressions: 9000, Results: 3, Spend: 900}, made, PlayLost},
		"no lead for enough money":    {learning.CreativeInsights{Impressions: 3000, Spend: 400}, made, PlayLost},
		"no lead for little money":    {learning.CreativeInsights{Impressions: 3000, Spend: 150}, made, PlayRunning},
		"two leads are not enough":    {learning.CreativeInsights{Impressions: 3000, Results: 2, Spend: 60}, made, PlayRunning},
		"too few people saw it":       {learning.CreativeInsights{Impressions: 900, Results: 6, Spend: 100}, made, PlayRunning},
		"about the same":              {learning.CreativeInsights{Impressions: 3000, Results: 5, Spend: 500}, made, PlayRunning},
		"made before it was proposed": {learning.CreativeInsights{Impressions: 3000, Results: 6, Spend: 300}, before, PlayProposed},
	} {
		plays := []Play{{ID: "question.pain", Status: PlayProposed, Better: "x", CreatedAt: playNow.Format(time.RFC3339)}}
		mine := ad("question.pain", c.made, c.ours)
		ev := PlayEvidence{Versions: []learning.PlayVersion{{ID: mine.VersionID, Play: "question.pain", CreatedAt: c.made}},
			Ads: []learning.AdResult{usual, mine}, MinResults: 3}
		got := JudgePlays(plays, ev, playNow.AddDate(0, 0, 9))[0]
		if got.Status != c.status {
			t.Errorf("%s: %s (%s) %s", name, got.Status, got.Reason, got.Results)
		}
		if (got.Status == PlayWon || got.Status == PlayLost) && (got.Reason == "" || got.Results == "") {
			t.Errorf("%s: a verdict needs its reason and numbers: %+v", name, got)
		}
	}
}

func TestJudgePlaysByViewersAndPosts(t *testing.T) {
	made := playNow.AddDate(0, 0, 1)
	play := func(status string) []Play {
		return []Play{{ID: "question.pain", Status: status, Better: "x", CreatedAt: playNow.Format(time.RFC3339)}}
	}
	versions := []learning.PlayVersion{{ID: uuid.New(), Play: "question.pain", CreatedAt: made}}
	// No leads on either side: the opening that holds more viewers wins.
	ev := PlayEvidence{Versions: versions, MinResults: 3, Ads: []learning.AdResult{
		ad("", made, learning.CreativeInsights{Impressions: 5000, Views3s: 1000, Spend: 100}),
		ad("question.pain", made, learning.CreativeInsights{Impressions: 5000, Views3s: 1500, Spend: 100})}}
	if got := JudgePlays(play(PlayRunning), ev, playNow)[0]; got.Status != PlayWon || !strings.Contains(got.Results, "30%") {
		t.Fatalf("viewers held: %+v", got)
	}

	post := func(p string, views, likes int64) learning.PostResult {
		return learning.PostResult{Platform: "youtube", PostFigures: learning.PostFigures{Views: views, Likes: likes, Play: p, MadeAt: made}}
	}
	posts := func(ours, others int64, n int) []learning.PostResult {
		var out []learning.PostResult
		for i := 0; i < n; i++ {
			out = append(out, post("question.pain", ours+int64(i), 1), post("", others+int64(i), 1))
		}
		return out
	}
	for name, c := range map[string]struct {
		posts  []learning.PostResult
		status string
	}{
		"more views win":            {posts(900, 300, 3), PlayWon},
		"fewer views lose":          {posts(100, 400, 3), PlayLost},
		"two posts are not enough":  {posts(900, 300, 2), PlayRunning},
		"a handful says nothing":    {posts(30, 10, 5), PlayRunning},
		"nothing to compare it to":  {[]learning.PostResult{post("question.pain", 900, 1), post("question.pain", 900, 1), post("question.pain", 900, 1)}, PlayRunning},
		"one lucky post is no rule": {[]learning.PostResult{post("question.pain", 9000, 1), post("question.pain", 300, 1), post("question.pain", 310, 1), post("", 300, 1), post("", 290, 1), post("", 320, 1)}, PlayRunning},
	} {
		got := JudgePlays(play(PlayProposed), PlayEvidence{Versions: versions, Posts: c.posts, MinResults: 3}, playNow)[0]
		if got.Status != c.status || got.Uses != 1 {
			t.Errorf("%s: %+v", name, got)
		}
	}
	// A won play stays won while its numbers say nothing new, and a lost one is closed.
	if got := JudgePlays(play(PlayWon), PlayEvidence{Versions: versions, MinResults: 3}, playNow)[0]; got.Status != PlayWon {
		t.Fatalf("still won: %+v", got)
	}
	if got := JudgePlays(play(PlayWon), PlayEvidence{Versions: versions, Posts: posts(100, 400, 3), MinResults: 3}, playNow)[0]; got.Status != PlayLost || got.ClosedAt == "" {
		t.Fatalf("its own numbers turned: %+v", got)
	}
}

// Ideas that every distributor gets follow the plays of all of them: won in more places first, lost
// in more places out, and no business's own figures.
func TestSharedPlays(t *testing.T) {
	p := func(id, status string, score float64) Play {
		return Play{ID: id, Status: status, Score: score, Better: "Do " + id, Results: "5 leads for KES 40 each."}
	}
	lists := [][]Play{
		{p("a.strong", PlayProposed, 90), p("b.won", PlayWon, 10), p("c.lost", PlayLost, 99), p("d.off", PlayRetired, 80)},
		{p("a.strong", PlayRunning, 95), p("b.won", PlayProposed, 10), p("c.lost", PlayProposed, 99), p("e.split", PlayWon, 5)},
		{p("e.split", PlayLost, 5)},
	}
	got := sharedPlays(lists)
	want := []PlaySignal{{ID: "b.won", Text: "Do b.won", Won: true}, {ID: "a.strong", Text: "Do a.strong"}, {ID: "e.split", Text: "Do e.split"}}
	if !slices.Equal(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	if len(sharedPlays(nil)) != 0 {
		t.Fatal("no business, no plays")
	}

	meta := map[string]any{PlaysKey: []Play{p("c.lost", PlayLost, 1), p("d.off", PlayRetired, 1), {ID: "f.owner", Status: PlayRetired, ByOwner: true}}}
	for id, closed := range map[string]bool{"c.lost": true, "f.owner": true, "d.off": false, "a.strong": false, "": false} {
		if ClosedPlay(meta, id) != closed {
			t.Errorf("ClosedPlay(%q) = %v", id, !closed)
		}
	}
}

func TestSharedPlaysReadOneBusinessType(t *testing.T) {
	db := openDB(t)
	ctx := context.Background()
	kind := "t" + uuid.NewString()[:8]
	for i, status := range []string{PlayWon, PlayProposed} {
		db.Tenant.UpdateOneID(seedTenant(t, db)).SetBusinessType(kind).
			SetMetadata(map[string]any{PlaysKey: []Play{{ID: "question.pain", Status: status, Better: "Ask first", Score: float64(i)}}}).ExecX(ctx)
	}
	db.Tenant.UpdateOneID(seedTenant(t, db)).SetBusinessType(kind).SetMetadata(map[string]any{"keep": "me"}).ExecX(ctx)
	db.Tenant.UpdateOneID(seedTenant(t, db)).SetBusinessType(kind + "x").
		SetMetadata(map[string]any{PlaysKey: []Play{{ID: "other.trade", Status: PlayWon, Better: "No"}}}).ExecX(ctx)
	got, err := SharedPlays(ctx, db, kind)
	if err != nil || !slices.Equal(got, []PlaySignal{{ID: "question.pain", Text: "Ask first", Won: true}}) {
		t.Fatalf("got %+v, %v", got, err)
	}
}

func TestSetPlayIsTheOwnersChoice(t *testing.T) {
	db := openDB(t)
	tid := seedTenant(t, db)
	ctx := context.Background()
	meta := scanMeta(t, playMeta)
	meta["keep"] = "me"
	db.Tenant.UpdateOneID(tid).SetMetadata(meta).ExecX(ctx)
	build := func(at time.Time) {
		t.Helper()
		if err := UpdatePlays(ctx, db, tid, func(m map[string]any, prev []Play) ([]Play, error) { return BuildPlays(prev, m, at), nil }); err != nil {
			t.Fatal(err)
		}
	}
	read := func(id string) Play {
		t.Helper()
		m := db.Tenant.GetX(ctx, tid).Metadata
		if m["keep"] != "me" {
			t.Fatalf("other keys stay: %v", m)
		}
		for _, p := range ReadPlays(m) {
			if p.ID == id {
				return p
			}
		}
		t.Fatalf("no play %s", id)
		return Play{}
	}
	build(playNow)
	if err := SetPlay(ctx, db, tid, "story.outcome", false, playNow); err != nil {
		t.Fatal(err)
	}
	build(playNow.AddDate(1, 0, 0))
	if p := read("story.outcome"); p.Status != PlayRetired || !p.ByOwner {
		t.Fatalf("off stays off: %+v", p)
	}
	if err := SetPlay(ctx, db, tid, "story.outcome", true, playNow.AddDate(1, 0, 1)); err != nil {
		t.Fatal(err)
	}
	if p := read("story.outcome"); p.Status != PlayProposed || p.ByOwner || p.Reason != "" {
		t.Fatalf("on again: %+v", p)
	}
	if err := SetPlay(ctx, db, tid, "no.such", false, playNow); !errors.Is(err, ErrPlayNotFound) {
		t.Fatalf("unknown play: %v", err)
	}
}
