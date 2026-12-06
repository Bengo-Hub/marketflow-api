package worker

import (
	"encoding/json"
	"testing"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/integrations/meta"
)

func TestGroupByVersionSumsEachCreativesAds(t *testing.T) {
	var rows []meta.Insights
	if err := json.Unmarshal([]byte(`[
		{"ad_id":"main","impressions":"1000","clicks":"10","spend":"40.5","actions":[{"action_type":"video_view","value":"250"},{"action_type":"lead","value":"2"}],"video_thruplay_watched_actions":[{"action_type":"video_view","value":"50"}]},
		{"ad_id":"hookB","impressions":"800","spend":"30","actions":[{"action_type":"video_view","value":"100"}]},
		{"ad_id":"stranger","impressions":"5","spend":"1"}
	]`), &rows); err != nil {
		t.Fatal(err)
	}
	a, b := uuid.New(), uuid.New()
	got := groupByVersion(map[string]uuid.UUID{"main": a, "hookB": b}, rows)
	if len(got) != 2 || len(got[a]) != 1 || got[a][0].Views3s != 250 || got[a][0].ThruPlays != 50 || got[a][0].Res != 2 || got[a][0].Spend != 40.5 {
		t.Fatalf("grouped %+v", got)
	}
	// The loser stays marked on every later tick, the winner never is.
	done := map[string]bool{"hookB": true}
	if !allPaused(got[b], done) || allPaused(got[a], done) || allPaused(nil, done) {
		t.Fatal("only the paused creative is marked")
	}
	if got[b][0].Impressions != 800 || got[b][0].Res != 0 {
		t.Fatalf("hook B %+v", got[b])
	}
}
