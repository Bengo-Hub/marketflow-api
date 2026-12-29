package creative

import (
	"context"
	"regexp"
	"strings"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent/creativebrief"
	"github.com/bengobox/marketflow-api/internal/ent/creativeversion"
	"github.com/bengobox/marketflow-api/internal/modules/learning"
)

// The research play a video or poster follows (marketingos/plays.go). It starts on the idea the
// brief was made from, a script may name another one, and every later version of the same video or
// poster keeps it, so the results of the ads and posts are counted for the right play.

const (
	// metaStrategy is what the script's writer took from the research and what it expects
	// (marketflow-ai team.Strategy).
	metaStrategy = "strategy"
	// offeringPlay is the play of the day's idea in an autopilot brief's offering.
	offeringPlay = "today_play"
)

// playIDPattern is the shape of a play id: labels joined with dots (marketingos playID).
var playIDPattern = regexp.MustCompile(`^[a-z_]{2,40}(\.[a-z_]{2,40}){0,3}$`)

// cleanPlay is v as a play id, "" when it is not one.
func cleanPlay(v any) string {
	id := strings.TrimSpace(str(v))
	if !playIDPattern.MatchString(id) {
		return ""
	}
	return id
}

// briefPlay is the play a brief was made for, "" for none.
func briefPlay(meta, offering map[string]any) string {
	if id := cleanPlay(meta[learning.PlayKey]); id != "" {
		return id
	}
	return cleanPlay(offering[offeringPlay])
}

// withPlay returns a new version's metadata with the play it follows: its own, else that of the
// version it was made from, else the brief's. A failed read costs the play, never the version.
func (s *Service) withPlay(ctx context.Context, tenantID, briefID uuid.UUID, parent *uuid.UUID, meta map[string]any) map[string]any {
	if learning.PlayOf(meta) != "" {
		return meta
	}
	play := ""
	if parent != nil {
		if p, err := s.db.CreativeVersion.Query().
			Where(creativeversion.ID(*parent), creativeversion.TenantID(tenantID)).Only(ctx); err == nil {
			play = cleanPlay(p.Metadata[learning.PlayKey])
		}
	}
	if play == "" {
		if b, err := s.db.CreativeBrief.Query().
			Where(creativebrief.ID(briefID), creativebrief.TenantID(tenantID)).Only(ctx); err == nil {
			play = briefPlay(b.Metadata, b.Offering)
		}
	}
	if play == "" {
		return meta
	}
	if meta == nil {
		meta = map[string]any{}
	}
	meta[learning.PlayKey] = play
	return meta
}

// keepStrategy stores a written script's strategy on the version, and the play it follows when it
// names one; without one the play the version already has stays.
func keepStrategy(meta, strategy map[string]any) {
	if len(strategy) == 0 {
		delete(meta, metaStrategy)
		return
	}
	meta[metaStrategy] = strategy
	if id := cleanPlay(strategy["play"]); id != "" {
		meta[learning.PlayKey] = id
	}
}
