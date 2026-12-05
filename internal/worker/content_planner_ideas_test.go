package worker

import (
	"context"
	"reflect"
	"testing"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/modules/todayprompts"
)

// The content planner gets today's ideas as short lines, and nothing without Redis.
func TestPlannerIdeas(t *testing.T) {
	got := ideaLines([]todayprompts.Prompt{{Title: "Coding at 8", Angle: "a parent sees the first app"}, {Title: "Robotics club"}, {Title: " "}})
	if !reflect.DeepEqual(got, []string{"Coding at 8: a parent sees the first app", "Robotics club"}) {
		t.Fatalf("lines = %v", got)
	}
	if plannerIdeas(context.Background(), nil, nil, uuid.New()) != nil {
		t.Fatal("ideas without Redis")
	}
}
