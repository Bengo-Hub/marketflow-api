package creative

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"entgo.io/ent/dialect/sql"
	"entgo.io/ent/dialect/sql/sqljson"
	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/creativebrief"
	"github.com/bengobox/marketflow-api/internal/httpapi"
	"github.com/bengobox/marketflow-api/internal/platform/leadresponse"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
)

// Story series (owner, 2026-12-05, Growth and up): short drama-style video ads in episodes, the
// way micro-drama apps hold viewers. The same characters appear in every episode, each episode
// opens on a hook within two seconds, builds, turns and ends on a cliffhanger, and the finale
// resolves the story with the offering and the one next step. It is the teaser series' planner
// with kind "story": each episode is an ordinary brief with metadata.series (SeriesPart), so the
// Studio, the writer, the scheduler and the post dialog handle it like any ad. The series bible
// (premise, genre, cast) rides on every episode so each script keeps the same people.

// SeriesKindStory marks a story series part.
const SeriesKindStory = "story"

// Story stages (marketflow-ai team.StageEpisode and StageFinale).
const (
	StoryEpisodeStage = "episode"
	StoryFinaleStage  = "finale"
)

// Story plan gate and limits (subscriptions-api catalogue, 2026-12-05).
const (
	FeatureStorySeries        = "marketflow_story_series"
	FeatureStoryIdeas         = "marketflow_story_ideas"
	LimitStoryEpisodesMonthly = "story_episodes_monthly"
	// StoryEpisodeCapKey is the per-episode provider-cost cap (platform, a tenant may lower it).
	StoryEpisodeCapKey = "story.max_episode_usd"
)

// Story series limits.
const (
	storyMinEpisodes     = 3
	storyMaxEpisodes     = 8
	storyDefaultEpisodes = 4
	storyMaxCast         = 4
	storyDefaultSeconds  = 30
	storyMinSeconds      = 15
	storyMaxSeconds      = 60
	defaultEpisodeCapUSD = 4.0
)

func init() {
	studioFeatureWords[FeatureStorySeries] = "story series"
	studioFeatureWords[FeatureStoryIdeas] = "story ideas made for you"
}

// StoryCast is one recurring character.
type StoryCast struct {
	Name string `json:"name"`
	Role string `json:"role"`           // "the shop owner", "the rival", "the customer"
	Look string `json:"look,omitempty"` // how they look, so every episode draws the same person
	// Voice is the character's voice gender ("female", "male" or "").
	Voice string `json:"voice,omitempty"`
}

// StoryBible is what every episode of a series shares.
type StoryBible struct {
	Premise string      `json:"premise"`
	Genre   string      `json:"genre,omitempty"` // drama, comedy, romance, mystery, inspiring
	Cast    []StoryCast `json:"cast"`
}

// StorySeriesInput creates a story series.
type StorySeriesInput struct {
	Title     string         `json:"title"`
	Offering  map[string]any `json:"offering"`
	Audiences []string       `json:"audiences"`
	Language  string         `json:"language"`
	Episodes  int            `json:"episodes"`
	// StartAt is the first episode's post time; each next one follows IntervalDays later.
	StartAt      time.Time  `json:"start_at"`
	IntervalDays int        `json:"interval_days"`
	Bible        StoryBible `json:"bible"`
	// Beats are the owner's own episode lines, one per episode (the last is the finale); empty
	// ones are left to the writer, who follows the bible.
	Beats []string `json:"beats"`
	CTA   string   `json:"cta"`
}

func (in *StorySeriesInput) validate(now time.Time) error {
	in.Title = strings.TrimSpace(in.Title)
	if in.Title == "" || utf8.RuneCountInString(in.Title) > 120 {
		return invalid("title is required (max 120 characters)")
	}
	if name, _ := in.Offering["name"].(string); strings.TrimSpace(name) == "" {
		return invalid("choose what the story is about")
	}
	if in.Episodes == 0 {
		in.Episodes = storyDefaultEpisodes
	}
	if in.Episodes < storyMinEpisodes || in.Episodes > storyMaxEpisodes {
		return invalid(fmt.Sprintf("a story series has %d to %d episodes", storyMinEpisodes, storyMaxEpisodes))
	}
	if in.IntervalDays == 0 {
		in.IntervalDays = 1
	}
	if in.IntervalDays < 1 || in.IntervalDays > 14 {
		return invalid("days between episodes is 1 to 14")
	}
	if in.StartAt.IsZero() || in.StartAt.Before(now) {
		in.StartAt = now.Add(24 * time.Hour).Truncate(time.Hour)
	}
	b := &in.Bible
	b.Premise, b.Genre, in.CTA = strings.TrimSpace(b.Premise), strings.ToLower(strings.TrimSpace(b.Genre)), strings.TrimSpace(in.CTA)
	if b.Premise == "" || utf8.RuneCountInString(b.Premise) > 600 {
		return invalid("the premise is required (max 600 characters)")
	}
	if utf8.RuneCountInString(b.Genre) > 40 || utf8.RuneCountInString(in.CTA) > seriesMaxText {
		return invalid("genre or call to action is too long")
	}
	if len(b.Cast) == 0 || len(b.Cast) > storyMaxCast {
		return invalid(fmt.Sprintf("a story has 1 to %d characters", storyMaxCast))
	}
	for i := range b.Cast {
		c := &b.Cast[i]
		c.Name, c.Role, c.Look, c.Voice = strings.TrimSpace(c.Name), strings.TrimSpace(c.Role), strings.TrimSpace(c.Look), strings.ToLower(strings.TrimSpace(c.Voice))
		if c.Name == "" || utf8.RuneCountInString(c.Name) > 40 || utf8.RuneCountInString(c.Role) > 80 || utf8.RuneCountInString(c.Look) > 200 {
			return invalid("each character needs a name (max 40), a role (max 80) and a look (max 200)")
		}
		if c.Voice != "" && c.Voice != "female" && c.Voice != "male" {
			return invalid("a character's voice is female or male")
		}
	}
	if len(in.Beats) > in.Episodes {
		return invalid("one beat per episode at most")
	}
	for i := range in.Beats {
		if in.Beats[i] = strings.TrimSpace(in.Beats[i]); utf8.RuneCountInString(in.Beats[i]) > seriesMaxText {
			return invalid(fmt.Sprintf("each beat is limited to %d characters", seriesMaxText))
		}
	}
	return nil
}

// plan is the episodes in order, with the post times and the "next episode" lines in the
// business's own time zone.
func (in StorySeriesInput) plan(id string, loc *time.Location) []SeriesPart {
	out := make([]SeriesPart, in.Episodes)
	bible := in.Bible
	for i := range out {
		at := in.StartAt.Add(time.Duration(i*in.IntervalDays) * 24 * time.Hour)
		p := SeriesPart{ID: id, Index: i + 1, Total: in.Episodes, Kind: SeriesKindStory, Stage: StoryEpisodeStage,
			PublishAt: at.UTC().Format(time.RFC3339), CTA: in.CTA, Story: &bible}
		if i < len(in.Beats) {
			p.Clue = in.Beats[i]
		}
		if i == in.Episodes-1 {
			p.Stage = StoryFinaleStage
		} else {
			next := in.StartAt.Add(time.Duration((i+1)*in.IntervalDays) * 24 * time.Hour).In(loc)
			p.Next = fmt.Sprintf("Episode %d on %s", i+2, next.Format("Mon 2 Jan 15:04"))
		}
		out[i] = p
	}
	return out
}

// storyTitle names an episode's brief.
func storyTitle(title string, p SeriesPart) string {
	if p.Stage == StoryFinaleStage {
		return fmt.Sprintf("%s: episode %d, the finale", title, p.Index)
	}
	return fmt.Sprintf("%s: episode %d of %d", title, p.Index, p.Total)
}

// CreateStorySeries makes the briefs of a story series, in order. Episodes are awareness ads; the
// finale asks for the one next step.
func (s *Service) CreateStorySeries(ctx context.Context, tenantID uuid.UUID, createdBy *uuid.UUID, in StorySeriesInput) ([]*ent.CreativeBrief, error) {
	if err := in.validate(s.nowFn()); err != nil {
		return nil, err
	}
	if err := s.CheckStudioFeature(ctx, tenantID, FeatureStorySeries); err != nil {
		return nil, err
	}
	if err := s.checkStoryRoom(ctx, tenantID, in.Episodes); err != nil {
		return nil, err
	}
	var tenant *ent.Tenant
	if t, err := s.db.Tenant.Get(ctx, tenantID); err == nil {
		tenant = t
	}
	parts := in.plan(uuid.NewString(), leadresponse.TenantLocation(tenant))
	out := make([]*ent.CreativeBrief, 0, len(parts))
	for _, p := range parts {
		title, objective := storyTitle(in.Title, p), "awareness"
		if p.Stage == StoryFinaleStage {
			objective = "leads"
		}
		bi := BriefInput{Title: &title, Offering: in.Offering, Objective: &objective, Audiences: in.Audiences,
			Metadata: map[string]any{MetaSeries: p}}
		if in.Language != "" {
			lang := in.Language
			bi.Language = &lang
		}
		b, err := s.CreateBrief(ctx, tenantID, createdBy, bi)
		if err != nil {
			return out, err
		}
		out = append(out, b)
	}
	return out, nil
}

// StoryLimitError is a series that would take the tenant past story_episodes_monthly.
type StoryLimitError struct{ Limit, Used, Asked int }

func (e *StoryLimitError) Error() string {
	return fmt.Sprintf("your plan allows %d story episodes a month and %d are used; this series has %d. Make a shorter series or upgrade your plan", e.Limit, e.Used, e.Asked)
}

func (e *StoryLimitError) Is(target error) bool { return target == ErrRemixLimit } // a usage limit, 402

// checkStoryRoom refuses a series that would pass story_episodes_monthly. Like every Studio
// check it lets the request through when it cannot be sure (no plan read, no limit, a failed count).
func (s *Service) checkStoryRoom(ctx context.Context, tenantID uuid.UUID, episodes int) error {
	if s.studio == nil || s.studio.Limit == nil || s.studioExempt(ctx, tenantID) {
		return nil
	}
	n, has, known := s.studio.Limit(ctx, tenantID.String(), LimitStoryEpisodesMonthly)
	if !known || !has || n < 0 {
		return nil
	}
	used, err := s.StoryEpisodesUsed(ctx, tenantID)
	if err != nil {
		s.logger.Warn("story episode count failed, allowing")
		return nil
	}
	if used+episodes <= n {
		return nil
	}
	return &StoryLimitError{Limit: n, Used: used, Asked: episodes}
}

// StoryEpisodesUsed counts the story episodes planned this period (their briefs).
func (s *Service) StoryEpisodesUsed(ctx context.Context, tenantID uuid.UUID) (int, error) {
	return s.db.CreativeBrief.Query().
		Where(creativebrief.TenantIDEQ(tenantID), creativebrief.CreatedAtGTE(s.remixPeriodStart(ctx, tenantID)),
			func(sel *sql.Selector) {
				sel.Where(sqljson.ValueEQ(creativebrief.FieldMetadata, SeriesKindStory, sqljson.Path(MetaSeries, "kind")))
			}).
		Count(ctx)
}

// storyVideoDefaults fits an episode's video: 9:16, 30 seconds when unset (15 to 60), the
// episode or finale template, the "next episode" line under an episode's end card and the call
// to action on the finale.
func storyVideoDefaults(in *VideoAdInput, s *SeriesPart) {
	if in.Format == "" {
		in.Format = "1080x1920"
	}
	if in.Seconds < storyMinSeconds || in.Seconds > storyMaxSeconds {
		in.Seconds = storyDefaultSeconds
	}
	if in.Approach == "" {
		in.Approach = "story-episode"
		if s.Stage == StoryFinaleStage {
			in.Approach = "story-finale"
		}
	}
	if s.Stage == StoryFinaleStage {
		if in.CTA == "" {
			in.CTA = s.CTA
		}
		return
	}
	if in.Subline == "" {
		in.Subline = s.Next
	}
	if in.CTA == "" {
		in.CTA = "Follow for the next episode"
	}
}

// storyEpisodeCap is the per-episode provider-cost cap in USD: the tenant's setting, else the
// platform's, else USD 4. A value that does not read as a positive number keeps the default.
func storyEpisodeCap(ctx context.Context, db *ent.Client, tenantID uuid.UUID) float64 {
	if v, err := strconv.ParseFloat(strings.TrimSpace(svcconfig.Value(ctx, db, tenantID, StoryEpisodeCapKey)), 64); err == nil && v > 0 {
		return v
	}
	return defaultEpisodeCapUSD
}

// StorySeries handles POST /api/v1/creative/story-series: the briefs of a new story series,
// episode 1 first and the finale last, each with its planned post time.
// @Summary Create a story series (3 to 8 drama-style episodes with recurring characters)
// @Description Answers the briefs of the new series, episode 1 first and the finale last, each with its planned post time. The series board (GET /creative/briefs/{id}/series) shows them in order with their statuses. Growth plan and up.
// @Tags Creative
// @Accept json
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param request body StorySeriesInput true "Series"
// @Success 201 {object} map[string]interface{}
// @Failure 400 {object} httpapi.ErrorResponse
// @Failure 403 {object} httpapi.ErrorResponse
// @Security bearerAuth
// @Router /creative/story-series [post]
func (h *Handler) StorySeries(w http.ResponseWriter, r *http.Request) {
	tid, ok := tenantOf(w, r)
	if !ok {
		return
	}
	var in StorySeriesInput
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&in); err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_body", "invalid json", nil)
		return
	}
	briefs, err := h.svc.CreateStorySeries(r.Context(), tid, briefCreator(r, nil), in)
	if err != nil {
		h.fail(w, err)
		return
	}
	httpapi.JSON(w, http.StatusCreated, map[string]any{"briefs": briefs})
}
