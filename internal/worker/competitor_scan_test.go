package worker

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/tenant"
	"github.com/bengobox/marketflow-api/internal/modules/marketingos"
	"github.com/bengobox/marketflow-api/internal/modules/tenant/metastore"
)

// scanBody is what the scan sends to marketflow-ai.
type scanBody struct {
	TenantID    string            `json:"tenant_id"`
	Queries     []string          `json:"queries"`
	Country     string            `json:"country"`
	Regions     map[string]string `json:"regions"`
	Competitors int               `json:"competitors"`
	Brand       string            `json:"brand"`
}

// newTestScan is a scan of one tenant only: other tests share the database, and the scan must
// neither ask nor change their rows.
func newTestScan(t *testing.T, db *ent.Client, only uuid.UUID, answer func(scanBody) (int, string)) (*CompetitorScan, *[]scanBody) {
	t.Helper()
	sent := &[]scanBody{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b scanBody
		_ = json.NewDecoder(r.Body).Decode(&b)
		*sent = append(*sent, b)
		code, reply := answer(b)
		w.WriteHeader(code)
		_, _ = w.Write([]byte(reply))
	}))
	t.Cleanup(srv.Close)
	c := NewCompetitorScan(db, srv.URL, "k", zap.NewNop())
	c.feed = nil // the research feed has its own tests (marketingos)
	c.claim = func(_ context.Context, key string, _ time.Duration) bool {
		return strings.HasSuffix(key, only.String())
	}
	return c, sent
}

// A business is scanned once, keeps the winners, and is not asked again until something is due.
func TestCompetitorScanAsksOnlyWhatIsDue(t *testing.T) {
	db := openWorkerTestDB(t)
	ctx := context.Background()
	id := seedTenant(t, db, "cscan")
	// Generic business: a Forever business inherits the shared competitors (forever_brand.go).
	db.Tenant.UpdateOneID(id).SetBusinessType("generic").SetCountry("UG").SetMetadata(map[string]any{
		"competitors":       []string{"rival.co.ug", "zola.com"},
		"marketing_context": map[string]any{"positioning": "Fresh cakes in Nakuru", "offers": []string{"Birthday cakes"}},
	}).ExecX(ctx)
	c, sent := newTestScan(t, db, id, func(b scanBody) (int, string) {
		if len(b.Queries) == 1 { // the second round: zola.com anywhere
			return 200, `{"results":[{"query":"zola.com","region":"anywhere","ads":[{"ad_creative_id":"Z1","advertiser":"Zola","format":"video","total_days_shown":90}]}]}`
		}
		return 200, `{"results":[{"query":"rival.co.ug","region":"2800","ads":[{"ad_creative_id":"R1","advertiser":"Rival","format":"video","total_days_shown":40,"still_running":true,"score":80}]},
			{"query":"zola.com","region":"2800"}],"summary":"brief"}`
	})
	now := time.Date(2026, 12, 29, 6, 0, 0, 0, time.UTC)
	c.now = func() time.Time { return now }
	c.tick(ctx, tenant.ID(id))
	c.tick(ctx, tenant.ID(id)) // nothing is due a moment later
	if len(*sent) != 1 {
		t.Fatalf("one scan, got %d", len(*sent))
	}
	b := (*sent)[0]
	if b.Country != "UG" || b.Competitors != 2 || len(b.Queries) != 2 || len(b.Regions) != 0 || !strings.Contains(b.Brand, "Fresh cakes in Nakuru") || !strings.Contains(b.Brand, "Birthday cakes") {
		t.Fatalf("country, list length and brand go along, at home first: %+v", b)
	}
	m := db.Tenant.GetX(ctx, id).Metadata
	if scan := marketingos.ReadScan(m); scan.Summary != "brief" || len(scan.Winners()) != 1 || m["competitors"] == nil {
		t.Fatalf("winners and summary kept, the list untouched: %+v", scan)
	}
	// The next day the competitor with no ads at home is looked for everywhere, and only that one.
	now = now.Add(24 * time.Hour)
	c.tick(ctx, tenant.ID(id))
	if len(*sent) != 2 || strings.Join((*sent)[1].Queries, ",") != "zola.com" || (*sent)[1].Regions["zola.com"] != "anywhere" || (*sent)[1].Competitors != 2 {
		t.Fatalf("anywhere after nothing at home: %+v", (*sent)[1:])
	}
	if w := marketingos.ReadScan(db.Tenant.GetX(ctx, id).Metadata).Winners(); len(w) != 2 || w[0].CreativeID != "Z1" {
		t.Fatalf("both competitors' winners are there: %+v", w)
	}
	// A quiet week later nothing is due: the round is stamped without a search.
	now = now.Add(7 * 24 * time.Hour)
	c.tick(ctx, tenant.ID(id))
	if at := marketingos.ReadScan(db.Tenant.GetX(ctx, id).Metadata).At(); len(*sent) != 2 || !at.Equal(now) {
		t.Fatalf("the weekly round costs no search: %d scans, stamped %v", len(*sent), at)
	}
}

// A business without competitors is never sent, and a list stored as something else does not stop
// the others.
func TestCompetitorScanSkipsEmptyLists(t *testing.T) {
	db := openWorkerTestDB(t)
	ctx := context.Background()
	for name, list := range map[string]any{"none": nil, "null": map[string]any{"competitors": nil}, "text": map[string]any{"competitors": "rival"}} {
		id := seedTenant(t, db, "cscan-"+name)
		u := db.Tenant.UpdateOneID(id).SetBusinessType("generic")
		if m, ok := list.(map[string]any); ok {
			u = u.SetMetadata(m)
		}
		u.ExecX(ctx)
		c, sent := newTestScan(t, db, id, func(scanBody) (int, string) { return 200, `{}` })
		c.tick(ctx, tenant.ID(id))
		if len(*sent) != 0 {
			t.Fatalf("%s: a business without competitors is never scanned", name)
		}
	}
}

// A failed scan is tried again later, not next week, and waits longer each time.
func TestCompetitorScanRetriesAFailure(t *testing.T) {
	db := openWorkerTestDB(t)
	ctx := context.Background()
	id := seedTenant(t, db, "cscan-fail")
	db.Tenant.UpdateOneID(id).SetBusinessType("generic").SetMetadata(map[string]any{"competitors": []string{"rival.co.ke"}}).ExecX(ctx)
	up := false
	c, sent := newTestScan(t, db, id, func(scanBody) (int, string) {
		if !up {
			return 500, ""
		}
		return 200, `{"results":[{"query":"rival.co.ke","region":"2404","ads":[{"advertiser":"Rival","format":"video","total_days_shown":40}]}]}`
	})
	now := time.Date(2026, 12, 29, 6, 0, 0, 0, time.UTC)
	c.now = func() time.Time { return now }
	for i, step := range []struct {
		wait time.Duration
		want int
	}{{0, 1}, {5 * time.Hour, 1}, {time.Hour, 2}, {6 * time.Hour, 2}, {6 * time.Hour, 3}} {
		now = now.Add(step.wait)
		c.tick(ctx, tenant.ID(id))
		if len(*sent) != step.want {
			t.Fatalf("step %d: %d tries, want %d", i, len(*sent), step.want)
		}
	}
	up = true
	now = now.Add(24 * time.Hour)
	c.tick(ctx, tenant.ID(id))
	m := db.Tenant.GetX(ctx, id).Metadata
	if len(marketingos.ReadScan(m).Winners()) != 1 || m[scanRetryKey] != nil {
		t.Fatalf("a good scan clears the retry: %v", m)
	}
}

func TestScanRetryBacksOff(t *testing.T) {
	now := time.Date(2026, 12, 29, 6, 0, 0, 0, time.UTC)
	r := scanRetry{}
	for i, want := range []time.Duration{6, 12, 24, 48, 48, 48} {
		r = r.after(now)
		if got := r.nextAt().Sub(now); got != want*time.Hour || r.Tries != i+1 {
			t.Fatalf("try %d waits %v, want %d h", i+1, got, want)
		}
	}
}

func TestScanReady(t *testing.T) {
	now := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	at := func(d time.Duration) string { return now.Add(-d).Format(time.RFC3339) }
	for name, c := range map[string]struct {
		prev marketingos.Scan
		due  int
		now  time.Time
		want bool
	}{
		"never scanned":                      {marketingos.Scan{}, 2, now, true},
		"nothing due":                        {marketingos.Scan{ScannedAt: at(48 * time.Hour)}, 0, now, false},
		"due a day later":                    {marketingos.Scan{ScannedAt: at(24 * time.Hour)}, 1, now, true},
		"due an hour later":                  {marketingos.Scan{ScannedAt: at(time.Hour)}, 1, now, false},
		"month used":                         {marketingos.Scan{ScannedAt: at(48 * time.Hour), ShareUsed: true}, 3, now, false},
		"month used, a new month":            {marketingos.Scan{ScannedAt: at(48 * time.Hour), ShareUsed: true}, 3, now.Add(12 * time.Hour), true},
		"platform used":                      {marketingos.Scan{ScannedAt: at(48 * time.Hour), QuotaUsed: true}, 3, now, false},
		"weekly round, month used":           {marketingos.Scan{ScannedAt: at(8 * 24 * time.Hour), ShareUsed: true}, 3, now, true},
		"weekly round without anything due":  {marketingos.Scan{ScannedAt: at(8 * 24 * time.Hour)}, 0, now, true},
		"new month, but nothing due anymore": {marketingos.Scan{ScannedAt: at(48 * time.Hour), ShareUsed: true}, 0, now.Add(12 * time.Hour), false},
	} {
		if got := scanReady(c.prev, c.due, c.now); got != c.want {
			t.Errorf("%s: %v, want %v", name, got, c.want)
		}
	}
}

// Never read competitors come first, then the longest unread, each at the right place.
func TestDueAsksOldestFirst(t *testing.T) {
	now := time.Date(2026, 12, 29, 6, 0, 0, 0, time.UTC)
	day := 24 * time.Hour
	won := []marketingos.ScanWinner{{Format: "video", DaysShown: 9}}
	read := func(d time.Duration) string { return now.Add(-d).Format(time.RFC3339) }
	prev := marketingos.Scan{Competitors: []marketingos.ScanCompetitor{
		{Query: "Recent", ReadAt: read(3 * day), Region: "2404", Winners: won},
		{Query: "Old", ReadAt: read(20 * day), Region: "2404", Winners: won},
		{Query: "Older abroad", ReadAt: read(30 * day), Region: "anywhere", Winners: won},
		{Query: "Empty home", ReadAt: read(2 * day), Region: "2404"},
		{Query: "Empty everywhere", ReadAt: read(20 * day), Region: "anywhere"},
		{Query: "Empty long ago", ReadAt: read(29 * day), Region: "anywhere"},
		{Query: "Never", Pending: true},
	}}
	got := dueAsks(prev, []string{"recent", "Old", "Older abroad", "Empty home", "Empty everywhere", "Empty long ago", "Never", "New"}, 14*day, now)
	want := "[{Never } {New } {Older abroad anywhere} {Empty long ago } {Old } {Empty home anywhere}]"
	if fmt.Sprint(got) != want {
		t.Fatalf("got  %v\nwant %s", got, want)
	}
	many := make([]string, maxAsks+5)
	for i := range many {
		many[i] = fmt.Sprintf("rival%d.co.ke", i)
	}
	if n := len(dueAsks(marketingos.Scan{}, many, 14*day, now)); n != maxAsks {
		t.Fatalf("one scan takes %d at most, got %d", maxAsks, n)
	}
}

// A round cut short by the quota keeps the earlier winners of competitors it could not search, and
// a removed competitor drops out.
func TestMergeScanKeepsEarlierWinners(t *testing.T) {
	now := time.Date(2026, 11, 8, 6, 0, 0, 0, time.UTC)
	const before = "2026-11-01T06:00:00Z"
	prev := marketingos.Scan{Competitors: []marketingos.ScanCompetitor{
		{Query: "a.co.ke", ReadAt: before, Winners: []marketingos.ScanWinner{{Advertiser: "A old"}}},
		{Query: "b.co.ke", ReadAt: before, Region: "anywhere", Winners: []marketingos.ScanWinner{{Advertiser: "B old"}}},
		{Query: "e.co.ke", ReadAt: before, Winners: []marketingos.ScanWinner{{Advertiser: "E old"}}},
		{Query: "gone.co.ke", Winners: []marketingos.ScanWinner{{Advertiser: "Gone"}}},
	}}
	var out scanResult
	if err := json.Unmarshal([]byte(`{"results":[{"query":"A.co.ke","region":"2404","ads":[{"advertiser":"A new"}]},{"query":"c.co.ke","error":"serpapi 500"},{"query":"e.co.ke","error":"serpapi 500"}],"share_used":true}`), &out); err != nil {
		t.Fatal(err)
	}
	got := mergeScan(prev, []string{"a.co.ke", "b.co.ke", "c.co.ke", "d.co.ke", "e.co.ke"}, out, now)
	per := got.Competitors
	if len(per) != 5 || !got.ShareUsed {
		t.Fatalf("one entry per listed competitor, removed ones dropped: %+v", got)
	}
	if per[0].Winners[0].Advertiser != "A new" || per[0].ReadAt != now.Format(time.RFC3339) || per[0].Region != "2404" {
		t.Fatalf("a searched competitor gets fresh winners: %+v", per[0])
	}
	if per[1].ReadAt != before || per[1].Winners[0].Advertiser != "B old" || per[1].Region != "anywhere" {
		t.Fatalf("an unsearched competitor keeps its earlier winners: %+v", per[1])
	}
	if per[2].Error != "serpapi 500" || per[2].Pending || !per[3].Pending || per[3].Error != "" {
		t.Fatalf("a failed new competitor shows the error, an unsearched new one is pending: %+v %+v", per[2], per[3])
	}
	if per[4].Error != "serpapi 500" || per[4].ReadAt != before || len(per[4].Winners) != 1 {
		t.Fatalf("a failed search keeps the earlier winners: %+v", per[4])
	}
	b, _ := json.Marshal(got)
	if strings.Contains(string(b), `"winners":null`) {
		t.Fatalf("no winners is stored as an empty list: %s", b)
	}
	// The next round finds the pending one, and its error is gone once it answers.
	var again scanResult
	_ = json.Unmarshal([]byte(`{"results":[{"query":"d.co.ke"},{"query":"e.co.ke","ads":[]}],"share_used":false}`), &again)
	next := mergeScan(got, []string{"d.co.ke", "e.co.ke"}, again, now).Competitors
	if next[0].Pending || next[0].Read().IsZero() || next[1].Error != "" || len(next[1].Winners) != 0 {
		t.Fatalf("answered now: %+v", next)
	}
}

// A fresh winner left untagged this time (details budget used) keeps its earlier tags by creative
// id, and the summary is replaced only by a new one.
func TestMergeScanCarriesTagsAndSummary(t *testing.T) {
	now := time.Date(2026, 11, 18, 6, 0, 0, 0, time.UTC)
	prev := marketingos.Scan{Summary: "old brief", Competitors: []marketingos.ScanCompetitor{
		{Query: "a.co.ke", Winners: []marketingos.ScanWinner{{CreativeID: "CR1", Tags: &marketingos.WinnerTags{HookType: "question"}}}},
	}}
	var out scanResult
	if err := json.Unmarshal([]byte(`{"results":[{"query":"a.co.ke","ads":[
		{"ad_creative_id":"CR1","format":"video","total_days_shown":50},
		{"ad_creative_id":"CR2","format":"image","total_days_shown":20,"tags":{"angle":"pain","relevance_score":0.66}}]}]}`), &out); err != nil {
		t.Fatal(err)
	}
	got := mergeScan(prev, []string{"a.co.ke"}, out, now)
	winners := got.Competitors[0].Winners
	if winners[0].Tags == nil || winners[0].Tags.HookType != "question" || winners[1].Tags.Angle != "pain" {
		t.Fatalf("earlier tags carried by creative id, fresh tags kept: %+v", winners)
	}
	if got.Summary != "old brief" {
		t.Fatalf("no new summary keeps the old one: %q", got.Summary)
	}
	out.Summary = "new brief"
	if got := mergeScan(prev, []string{"a.co.ke"}, out, now); got.Summary != "new brief" {
		t.Fatalf("a new summary replaces the old: %q", got.Summary)
	}
}

// What the job writes is what the readers read.
func TestStoredScanReadsBack(t *testing.T) {
	db := openWorkerTestDB(t)
	ctx := context.Background()
	id := seedTenant(t, db, "cscan-round")
	want := marketingos.Scan{ScannedAt: "2026-12-29T06:00:00Z", Summary: "brief", Competitors: []marketingos.ScanCompetitor{
		{Query: "a", ReadAt: "2026-12-29T06:00:00Z", Domain: "a.co.ke", Region: "2404", Winners: []marketingos.ScanWinner{
			{CreativeID: "CR1", Advertiser: "A", Format: "video", DaysShown: 40, StillRunning: true, Score: 80.5, DetailsLink: "https://adstransparency.google.com/x", Tags: &marketingos.WinnerTags{HookType: "question"}}}},
		{Query: "b", Pending: true, Winners: []marketingos.ScanWinner{}},
	}}
	if err := metastore.SetKeys(ctx, db, id, map[string]any{marketingos.CompetitorScanKey: want}); err != nil {
		t.Fatal(err)
	}
	a, _ := json.Marshal(want)
	b, _ := json.Marshal(marketingos.ReadScan(db.Tenant.GetX(ctx, id).Metadata))
	if string(a) != string(b) {
		t.Fatalf("stored\n%s\nread\n%s", a, b)
	}
}
