package adsmanager

import (
	"context"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/creativebrief"
	"github.com/bengobox/marketflow-api/internal/ent/creativeversion"
)

// boostGoals names each boost objective the way the owner reads it in Ads Manager.
var boostGoals = map[string]string{GoalLeads: "Leads", GoalSales: "Sales", GoalWhatsApp: "WhatsApp chats", GoalTraffic: "Website visits"}

// GoalName is what a boost is for in words ("Sales"), "" for a campaign that is no boost. Its campaign
// type says "lead_gen" whatever the goal.
func GoalName(c *ent.Campaign) string { return boostGoals[goalOf(launchOf(c).Plan.Objective)] }

// boostResults names what Meta counts as a result of each goal (meta.Insights.Results).
var boostResults = map[string]string{GoalLeads: "Forms sent", GoalSales: "WhatsApp chats", GoalWhatsApp: "WhatsApp chats"}

// ResultName is what the results of a boost are in words ("WhatsApp chats"), "" when nothing says so.
func ResultName(c *ent.Campaign) string { return boostResults[goalOf(launchOf(c).Plan.Objective)] }

// WentLive is when MarketFlow switched a boost on at Meta, zero for one that is not on yet.
func WentLive(c *ent.Campaign) time.Time {
	if st := launchOf(c).State; st.Stage == StageLive {
		return st.LiveAt
	}
	return time.Time{}
}

// boostTitleMax keeps the campaign name readable in Ads Manager's list.
const boostTitleMax = 60

// boostName is the Meta campaign name when the owner typed no headline (2026-12-08: "Boost 7 Dec
// 2026" said nothing about the ad): the ad's brief title, the goal and the start day, e.g.
// "POS for small shops · Leads · 8 Dec 2026". With no title it keeps "Boost" in front.
func boostName(title, objective string, start time.Time) string {
	title = strings.Join(strings.Fields(title), " ")
	if utf8.RuneCountInString(title) > boostTitleMax {
		r := []rune(title)
		title = strings.TrimSpace(string(r[:boostTitleMax-1])) + "…"
	}
	if title == "" {
		title = "Boost"
	}
	parts := []string{title}
	if g := boostGoals[objective]; g != "" {
		parts = append(parts, g)
	}
	return strings.Join(append(parts, start.UTC().Format("2 Jan 2006")), " · ")
}

// briefTitle is the title of the brief behind a version; "" when it cannot be read.
func (h *Handler) briefTitle(ctx context.Context, versionID uuid.UUID) string {
	b, err := h.DB.CreativeBrief.Query().
		Where(creativebrief.HasVersionsWith(creativeversion.IDEQ(versionID))).
		Select(creativebrief.FieldTitle).Only(ctx)
	if err != nil {
		return ""
	}
	return b.Title
}
