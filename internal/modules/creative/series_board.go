package creative

import (
	"context"
	"net/http"
	"sort"
	"time"

	"entgo.io/ent/dialect/sql"
	"entgo.io/ent/dialect/sql/sqljson"
	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/creativeasset"
	"github.com/bengobox/marketflow-api/internal/ent/creativebrief"
	"github.com/bengobox/marketflow-api/internal/ent/creativeversion"
	"github.com/bengobox/marketflow-api/internal/ent/publishjob"
	"github.com/bengobox/marketflow-api/internal/httpapi"
)

// Series board (owner, 2026-12-05): on any ad that is part of a teaser or story series the Studio
// shows the whole series in order, each part with its planned post time and where it stands, and
// a story series' bible (premise, genre, cast). The parts are found by their shared series id.

// Part statuses on the board, in the order an ad moves through them.
const (
	PartPlanned  = "planned"   // nothing made yet
	PartMaking   = "making"    // a version is queued or rendering
	PartFailed   = "failed"    // the latest version failed
	PartToReview = "to_review" // a version is ready for the owner to look at
	PartApproved = "approved"  // approved, not posted yet
	PartPosting  = "scheduled" // a post is planned or on its way
	PartPosted   = "posted"    // posted on at least one account
	PartArchived = "archived"  // the owner archived this part
)

// SeriesBoardPart is one ad of the series as the board shows it.
type SeriesBoardPart struct {
	BriefID uuid.UUID `json:"brief_id"`
	Title   string    `json:"title"`
	Index   int       `json:"index"`
	Total   int       `json:"total"`
	Stage   string    `json:"stage"`
	// Line is the part's clue (teaser) or beat (story), "" when the writer chooses it.
	Line      string     `json:"line,omitempty"`
	PublishAt string     `json:"publish_at,omitempty"`
	Status    string     `json:"status"`
	PostedAt  *time.Time `json:"posted_at,omitempty"`
	// Current marks the ad the board was opened from.
	Current bool `json:"current"`
}

// SeriesBoard is a series in order with a story series' bible.
type SeriesBoard struct {
	ID    string            `json:"id"`
	Kind  string            `json:"kind"` // teaser | story
	Total int               `json:"total"`
	CTA   string            `json:"cta,omitempty"`
	Story *StoryBible       `json:"story,omitempty"`
	Parts []SeriesBoardPart `json:"parts"`
}

// postState is what the publish jobs of one part say.
type postState struct {
	posted    bool
	postedAt  *time.Time
	scheduled bool
}

// partStatus is where one part stands: archived first, then what its posts say, then its latest
// live version (a rejected or superseded one does not count).
func partStatus(archived bool, versions []*ent.CreativeVersion, post postState) string {
	switch {
	case archived:
		return PartArchived
	case post.posted:
		return PartPosted
	case post.scheduled:
		return PartPosting
	}
	var latest *ent.CreativeVersion
	for _, v := range versions {
		if v.Status == "rejected" || v.Status == "superseded" {
			continue
		}
		if latest == nil || v.VersionNo > latest.VersionNo {
			latest = v
		}
	}
	if latest == nil {
		return PartPlanned
	}
	switch latest.Status {
	case "approved":
		return PartApproved
	case "ready":
		return PartToReview
	case "failed":
		return PartFailed
	default:
		return PartMaking
	}
}

// SeriesBoardFor is the series of the brief, nil (and no error) when the brief is a single ad.
func (s *Service) SeriesBoardFor(ctx context.Context, tenantID, briefID uuid.UUID) (*SeriesBoard, error) {
	b, err := s.brief(ctx, tenantID, briefID)
	if err != nil {
		return nil, err
	}
	part := SeriesOf(b.Metadata)
	if part == nil || part.ID == "" {
		return nil, nil
	}
	briefs, err := s.db.CreativeBrief.Query().
		Where(creativebrief.TenantIDEQ(tenantID), func(sel *sql.Selector) {
			sel.Where(sqljson.ValueEQ(creativebrief.FieldMetadata, part.ID, sqljson.Path(MetaSeries, "id")))
		}).
		Limit(storyMaxEpisodes + 2).
		All(ctx)
	if err != nil {
		return nil, err
	}
	ids := make([]uuid.UUID, 0, len(briefs))
	for _, x := range briefs {
		ids = append(ids, x.ID)
	}
	versions, err := s.db.CreativeVersion.Query().
		Where(creativeversion.TenantIDEQ(tenantID), creativeversion.BriefIDIn(ids...)).
		All(ctx)
	if err != nil {
		return nil, err
	}
	byBrief := map[uuid.UUID][]*ent.CreativeVersion{}
	versionBrief := map[uuid.UUID]uuid.UUID{}
	vids := make([]uuid.UUID, 0, len(versions))
	for _, v := range versions {
		byBrief[v.BriefID] = append(byBrief[v.BriefID], v)
		versionBrief[v.ID] = v.BriefID
		vids = append(vids, v.ID)
	}
	posts := map[uuid.UUID]postState{}
	if len(vids) > 0 {
		assets, err := s.db.CreativeAsset.Query().
			Where(creativeasset.TenantIDEQ(tenantID), creativeasset.VersionIDIn(vids...)).
			All(ctx)
		if err != nil {
			return nil, err
		}
		assetBrief := map[uuid.UUID]uuid.UUID{}
		aids := make([]uuid.UUID, 0, len(assets))
		for _, a := range assets {
			assetBrief[a.ID] = versionBrief[a.VersionID]
			aids = append(aids, a.ID)
		}
		if len(aids) > 0 {
			jobs, err := s.db.PublishJob.Query().
				Where(publishjob.TenantIDEQ(tenantID), publishjob.AssetIDIn(aids...)).
				All(ctx)
			if err != nil {
				return nil, err
			}
			for _, j := range jobs {
				bid := assetBrief[j.AssetID]
				st := posts[bid]
				switch j.Status {
				case "published":
					st.posted = true
					if j.PublishedAt != nil && (st.postedAt == nil || j.PublishedAt.Before(*st.postedAt)) {
						at := *j.PublishedAt
						st.postedAt = &at
					}
				case "pending", "uploading", "processing":
					st.scheduled = true
				}
				posts[bid] = st
			}
		}
	}

	board := &SeriesBoard{ID: part.ID, Kind: "teaser", Total: part.Total, CTA: part.CTA, Story: part.Story}
	if part.Kind == SeriesKindStory {
		board.Kind = SeriesKindStory
	}
	for _, x := range briefs {
		p := SeriesOf(x.Metadata)
		if p == nil {
			continue
		}
		st := posts[x.ID]
		board.Parts = append(board.Parts, SeriesBoardPart{
			BriefID: x.ID, Title: x.Title, Index: p.Index, Total: p.Total, Stage: p.Stage, Line: p.Clue,
			PublishAt: p.PublishAt, Status: partStatus(x.Status == "archived",byBrief[x.ID], st),
			PostedAt: st.postedAt, Current: x.ID == briefID,
		})
		if p.Index == p.Total && p.CTA != "" {
			board.CTA = p.CTA
		}
	}
	sort.Slice(board.Parts, func(i, j int) bool { return board.Parts[i].Index < board.Parts[j].Index })
	return board, nil
}

// SeriesBoard handles GET /api/v1/creative/briefs/{id}/series: the series the ad belongs to, in
// order, with each part's planned post time and status, and a story series' bible. A single ad
// answers 404 not_in_series.
// @Summary The teaser or story series an ad belongs to
// @Tags Creative
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param id path string true "Brief UUID"
// @Success 200 {object} SeriesBoard
// @Failure 404 {object} httpapi.ErrorResponse
// @Security bearerAuth
// @Router /creative/briefs/{id}/series [get]
func (h *Handler) SeriesBoard(w http.ResponseWriter, r *http.Request) {
	tid, ok := tenantOf(w, r)
	if !ok {
		return
	}
	id, ok := idParam(w, r)
	if !ok {
		return
	}
	board, err := h.svc.SeriesBoardFor(r.Context(), tid, id)
	if err != nil {
		h.fail(w, err)
		return
	}
	if board == nil {
		httpapi.Error(w, http.StatusNotFound, "not_in_series", "this ad is not part of a series", nil)
		return
	}
	httpapi.JSON(w, http.StatusOK, board)
}
