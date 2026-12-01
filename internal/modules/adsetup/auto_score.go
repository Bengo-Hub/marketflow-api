package adsetup

import (
	"context"
	"encoding/json"
	"math"
	"sort"
	"time"

	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/integrations/google"
	"github.com/bengobox/marketflow-api/internal/modules/googleads"
)

// The optimisation score series (plan section N): the daily run reads Customer.optimization_score
// and each running campaign's Campaign.optimization_score (0 to 1) and keeps one point a day in
// the account's metadata, at most scoreDays days per series, so the Monday summary and the
// campaign page can show the trend. A campaign Google stops scoring drops out after scoreDays.

// metaScore is the account metadata key of the series.
const metaScore = "optimisation_score"

// scoreDays bounds every series (owner: no unbounded growth; about four months).
const scoreDays = 120

// ScorePoint is one day's score (0 to 1).
type ScorePoint struct {
	Day   string  `json:"d"`
	Score float64 `json:"s"`
}

// ScoreSeries is the account's series and each campaign's.
type ScoreSeries struct {
	Account   []ScorePoint            `json:"account,omitempty"`
	Campaigns map[string][]ScorePoint `json:"campaigns,omitempty"`
	Names     map[string]string       `json:"names,omitempty"`
}

// scoresOf reads the series kept on an account.
func scoresOf(a *ent.ConnectedAccount) ScoreSeries {
	var s ScoreSeries
	if raw, ok := a.Metadata[metaScore]; ok {
		b, _ := json.Marshal(raw)
		_ = json.Unmarshal(b, &s)
	}
	return s
}

// addPoint sets day's score in list (one point a day), oldest first, and drops points older than
// scoreDays before day.
func addPoint(list []ScorePoint, day string, score float64) []ScorePoint {
	score = math.Round(score*10000) / 10000
	out := make([]ScorePoint, 0, len(list)+1)
	for _, p := range list {
		if p.Day != day {
			out = append(out, p)
		}
	}
	out = append(out, ScorePoint{Day: day, Score: score})
	sort.Slice(out, func(i, j int) bool { return out[i].Day < out[j].Day })
	return trimPoints(out, day)
}

func trimPoints(list []ScorePoint, day string) []ScorePoint {
	t, err := time.Parse(time.DateOnly, day)
	if err != nil {
		return list
	}
	oldest := t.AddDate(0, 0, -(scoreDays - 1)).Format(time.DateOnly)
	i := sort.Search(len(list), func(i int) bool { return list[i].Day >= oldest })
	return list[i:]
}

// recordScore reads and keeps today's scores; a failed read keeps the series as it was.
func (o *AutoOptimiser) recordScore(ctx context.Context, ads google.Ads, a *ent.ConnectedAccount) {
	account, ok, camps, err := ads.OptimisationScores(ctx, a.ExternalID)
	if err != nil {
		o.Logger.Debug("auto-optimiser: optimisation score not read", zap.String("error", safeErr(err)))
		return
	}
	fresh, err := o.H.DB.ConnectedAccount.Get(ctx, a.ID)
	if err != nil {
		return
	}
	s := scoresOf(fresh)
	day := o.now().UTC().Format(time.DateOnly)
	if ok {
		s.Account = addPoint(s.Account, day, account)
	}
	if s.Campaigns == nil {
		s.Campaigns = map[string][]ScorePoint{}
	}
	if s.Names == nil {
		s.Names = map[string]string{}
	}
	for _, c := range camps {
		if c.ID == "" {
			continue
		}
		s.Campaigns[c.ID] = addPoint(s.Campaigns[c.ID], day, c.Score)
		if c.Name != "" {
			s.Names[c.ID] = c.Name
		}
	}
	for id, list := range s.Campaigns {
		if list = trimPoints(list, day); len(list) == 0 {
			delete(s.Campaigns, id)
			delete(s.Names, id)
		} else {
			s.Campaigns[id] = list
		}
	}
	if err := googleads.PatchMetadata(ctx, o.H.DB, a.ID, map[string]any{metaScore: s}); err != nil {
		o.Logger.Debug("auto-optimiser: optimisation score not kept", zap.Error(err))
	}
}

// Trend is a series' latest score and its change over a week and four weeks (percentage points).
type Trend struct {
	Latest   float64  `json:"latest"`
	Day      string   `json:"day"`
	WeekAgo  *float64 `json:"week_ago,omitempty"`
	MonthAgo *float64 `json:"month_ago,omitempty"`
}

// TrendOf reads a series' trend (ok false when it is empty). The point for a week ago is the
// newest one on or before that day.
func TrendOf(list []ScorePoint) (Trend, bool) {
	if len(list) == 0 {
		return Trend{}, false
	}
	last := list[len(list)-1]
	t := Trend{Latest: last.Score, Day: last.Day}
	at, err := time.Parse(time.DateOnly, last.Day)
	if err != nil {
		return t, true
	}
	before := func(days int) *float64 {
		cut := at.AddDate(0, 0, -days).Format(time.DateOnly)
		for i := len(list) - 1; i >= 0; i-- {
			if list[i].Day <= cut {
				v := list[i].Score
				return &v
			}
		}
		return nil
	}
	t.WeekAgo, t.MonthAgo = before(7), before(28)
	return t, true
}
