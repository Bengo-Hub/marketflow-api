package creative

import (
	"context"
	"net/url"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"
)

// The Studio list: All returns active and archived ads, and each filter narrows it (owner,
// 2026-12-01); another tenant sees none of them.
func TestListBriefsFiltered(t *testing.T) {
	s := NewService(openDB(t), zap.NewNop())
	tid := newTenant(t, s.db)
	ctx := context.Background()
	mk := func(title string, offering map[string]any, objective, language string) uuid.UUID {
		b, err := s.CreateBrief(ctx, tid, nil, BriefInput{Title: ptr(title), Offering: offering, Objective: ptr(objective), Language: ptr(language)})
		if err != nil {
			t.Fatalf("create %s: %v", title, err)
		}
		return b.ID
	}
	mk("Shea butter launch", map[string]any{"name": "Shea Butter 250g", "source_id": "p1"}, "sales", "en")
	mk("December offer", map[string]any{"name": "10% off braids", "type": "PROMOTION"}, "leads", "sw")
	old := mk("Typed school ERP", map[string]any{"name": "School ERP"}, "awareness", "en")
	s.db.CreativeBrief.UpdateOneID(old).SetStatus("archived").SetUpdatedAt(time.Date(2026, 10, 1, 9, 0, 0, 0, time.UTC)).ExecX(ctx)

	count := func(q string) int {
		v, _ := url.ParseQuery(q)
		_, total, err := s.ListBriefsFiltered(ctx, tid, BriefFilterFrom(v), 20, 0)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return total
	}
	for q, want := range map[string]int{
		"":                                         2, // the default stays active only
		"status=archived":                          1,
		"status=all":                               3,
		"status=all&q=SHEA":                        1, // title, any case
		"status=all&q=braids":                      1, // the product's name inside the offering
		"status=all&q=10%25":                       1, // a typed % is literal
		"status=all&q=%25":                         1,
		"status=all&objective=leads":               1,
		"status=all&language=en":                   2,
		"status=all&source=promotion":              1,
		"status=all&source=catalogue":              1,
		"status=all&source=typed":                  1,
		"status=all&from=2026-11-01":               2,
		"status=all&to=2026-10-01":                 1, // To includes its whole day
		"status=all&language=en&source=catalogue":  1,
		"status=all&q=nothing-matches-this-at-all": 0,
	} {
		if got := count(q); got != want {
			t.Errorf("%q: %d, want %d", q, got, want)
		}
	}
	if _, total, _ := s.ListBriefsFiltered(ctx, uuid.New(), BriefFilter{Status: "all"}, 20, 0); total != 0 {
		t.Fatalf("another tenant sees %d briefs", total)
	}
	// Pages are stable: two pages of one hold different ads.
	p1, _, _ := s.ListBriefsFiltered(ctx, tid, BriefFilter{Status: "all"}, 1, 0)
	p2, _, _ := s.ListBriefsFiltered(ctx, tid, BriefFilter{Status: "all"}, 1, 1)
	if len(p1) != 1 || len(p2) != 1 || p1[0].ID == p2[0].ID {
		t.Fatal("pages overlap")
	}
}
