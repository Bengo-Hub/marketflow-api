package marketingos

import "testing"

// chat_turns_daily reaches marketflow-ai as the plan sets it, -1 (unlimited) included: dropping
// -1 made an unlimited plan read as a plan with no free turns at all.
func TestPlanChatTurns(t *testing.T) {
	cases := []struct {
		limits map[string]int
		want   int
	}{
		{map[string]int{"chat_turns_daily": 30}, 30},
		{map[string]int{"chat_turns_daily": -1}, -1},
		{map[string]int{"chat_turns_daily": 0}, 0},
		{map[string]int{}, 0},
		{nil, 0},
	}
	for _, c := range cases {
		if got := planChatTurns(c.limits); got != c.want {
			t.Errorf("planChatTurns(%v) = %d, want %d", c.limits, got, c.want)
		}
	}
}
