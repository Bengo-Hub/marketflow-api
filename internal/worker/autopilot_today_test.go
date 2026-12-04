package worker

import (
	"testing"

	"github.com/bengobox/marketflow-api/internal/modules/todayprompts"
)

func TestTodayOfferingPicksAVideoIdeaAboutTheAgentsOfferings(t *testing.T) {
	offerings := []map[string]any{
		{"source_id": "a", "name": "POS System"},
		{"source_id": "b", "name": "Tech Explorers"},
	}
	ideas := []todayprompts.Prompt{
		{Format: "poster", Offering: "POS System", Prompt: "poster idea"},
		{Format: "video", Offering: "Cloud hosting", Prompt: "not the agent's"},
		{Format: "video", Offering: "tech explorers", Prompt: "holiday coding idea", WhyToday: "Schools are closed."},
		{Format: "video", Offering: "POS System", Prompt: "festive rush idea"},
	}
	first := todayOffering(ideas, offerings, 0)
	if first == nil || first["source_id"] != "b" || first["today_angle"] != "holiday coding idea" || first["today_why"] != "Schools are closed." {
		t.Fatalf("run 0 = %+v", first)
	}
	if offerings[1]["today_angle"] != nil {
		t.Error("the agent's own offering snapshot was changed")
	}
	if second := todayOffering(ideas, offerings, 1); second["source_id"] != "a" {
		t.Errorf("run 1 = %+v", second)
	}
	if todayOffering(ideas[:2], offerings, 0) != nil || todayOffering(nil, offerings, 0) != nil {
		t.Error("an idea was used for no matching video")
	}
}
