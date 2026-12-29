package worker

import (
	"context"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/modules/custom_agents"
	"github.com/bengobox/marketflow-api/internal/modules/todayprompts"
)

// An autopilot agent with "use today's suggestions" (plan item 55, owner 2026-12-04) drafts the
// day's "Made for you today" video idea about one of its own offerings, with the idea as the
// script's angle, instead of the next offering in its rotation. With no idea for its offerings
// today (not written yet, or about other offerings) it rotates as before.

// todayRedis is where the day's ideas are cached (SetTodayIdeas); nil turns the input off.
var todayRedis *redis.Client

// SetTodayIdeas lets autopilot runs read the day's ideas from Redis (cmd/worker).
func SetTodayIdeas(rdb *redis.Client) { todayRedis = rdb }

// todayIdeas is the business's set for its local date, nil when none is cached.
func todayIdeas(ctx context.Context, db *ent.Client, tenantID uuid.UUID, now time.Time) []todayprompts.Prompt {
	if todayRedis == nil {
		return nil
	}
	date := now.In(tenantLocation(ctx, db, tenantID)).Format("2006-01-02")
	list, _ := todayprompts.Cached(ctx, todayRedis, tenantID, date)
	return list
}

// todayOffering is the agent offering the run's idea is about, with the idea added for the script
// (today_angle, today_why, today_play), or nil. Run n takes the n-th matching video idea, so a second run the
// same day takes the next one.
func todayOffering(ideas []todayprompts.Prompt, offerings []map[string]any, n int) map[string]any {
	type match struct {
		idea todayprompts.Prompt
		o    map[string]any
	}
	var matches []match
	for _, idea := range ideas {
		if idea.Format != "video" {
			continue
		}
		if o := custom_agents.OfferingByName(offerings, idea.Offering); o != nil {
			matches = append(matches, match{idea, o})
		}
	}
	if len(matches) == 0 {
		return nil
	}
	if n < 0 {
		n = 0
	}
	m := matches[n%len(matches)]
	out := make(map[string]any, len(m.o)+3)
	for k, v := range m.o {
		out[k] = v
	}
	out["today_angle"] = strings.TrimSpace(m.idea.Prompt)
	if m.idea.Play != "" {
		out["today_play"] = m.idea.Play // creative/play.go: the video counts for this play
	}
	if w := strings.TrimSpace(m.idea.WhyToday); w != "" {
		out["today_why"] = w
	}
	return out
}
