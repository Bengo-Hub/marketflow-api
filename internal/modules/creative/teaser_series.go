package creative

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/httpapi"
	"github.com/bengobox/marketflow-api/internal/platform/leadresponse"
)

// Teaser series (owner, 2026-11-30): a Studio ad type for every business. 3 to 5 linked short
// vertical ads build curiosity for a launch: the clues never name the product, each ends with a
// line pointing to the next ad, and the reveal names it with the launch date and one next step.
// Each part is an ordinary brief with metadata.series, so the Studio, the script writer, the post
// dialog and the scheduler handle it like any ad; the series id links them.

// MetaSeries is the brief metadata key holding a series part (SeriesPart).
const MetaSeries = "series"

// Series stages (marketflow-ai team.StageClue and StageReveal).
const (
	SeriesClueStage   = "clue"
	SeriesRevealStage = "reveal"
)

// Series limits.
const (
	seriesMinParts      = 3
	seriesMaxParts      = 5
	seriesDefaultParts  = 4
	seriesMinSeconds    = 6
	seriesMaxSeconds    = 15
	seriesClueSeconds   = 10
	seriesRevealSeconds = 15
	seriesMaxText       = 300
)

// SeriesPart is one ad of a series, as stored on its brief and sent to the script writer.
type SeriesPart struct {
	ID    string `json:"id"`
	Index int    `json:"index"`
	Total int    `json:"total"`
	Stage string `json:"stage"`
	Clue  string `json:"clue"`
	// Next points to the next ad ("Clue 2 on Fri 5 Dec"); "" on the reveal.
	Next      string `json:"next,omitempty"`
	PublishAt string `json:"publish_at,omitempty"` // RFC 3339, the planned post time
	Launch    string `json:"launch,omitempty"`
	Tagline   string `json:"tagline,omitempty"`
	CTA       string `json:"cta,omitempty"`
	Waitlist  string `json:"waitlist_url,omitempty"`
	// Kind is "" for a teaser series and SeriesKindStory for a story series (story_series.go).
	Kind string `json:"kind,omitempty"`
	// Story is a story series' bible (premise, genre, cast), on every episode so each script keeps
	// the same characters.
	Story *StoryBible `json:"story,omitempty"`
	// Teaser is the clue's end card line in place of the product name ("Something is coming").
	Teaser string `json:"teaser,omitempty"`
}

// SeriesOf reads a brief's series part, nil for a single ad.
func SeriesOf(meta map[string]any) *SeriesPart {
	raw, ok := meta[MetaSeries]
	if !ok || raw == nil {
		return nil
	}
	b, err := json.Marshal(raw)
	if err != nil {
		return nil
	}
	var s SeriesPart
	if json.Unmarshal(b, &s) != nil || s.Total < seriesMinParts || s.Index < 1 || s.Index > s.Total {
		return nil
	}
	if s.Kind == SeriesKindStory {
		s.Stage = StoryEpisodeStage
		if s.Index == s.Total {
			s.Stage = StoryFinaleStage
		}
		return &s
	}
	if s.Stage != SeriesRevealStage {
		s.Stage = SeriesClueStage
	}
	return &s
}

// SeriesClue reports a brief that is a clue of a teaser series (the product stays hidden).
func SeriesClue(meta map[string]any) bool {
	s := SeriesOf(meta)
	return s != nil && s.Kind == "" && s.Stage == SeriesClueStage
}

// defaultClues is the curiosity ladder of a series of n parts (n-1 clues and the reveal), the
// generic form of the Hadia plan: a covered object, then a close detail, then the moment it is
// for, then the reveal. Five parts add a hint of who it is for.
func defaultClues(n int) []string {
	cover := "The thing is covered (a cloth, a box, a shadow) with a question mark; nothing about it is shown or said"
	detail := "The cover lifts a little: one close detail (a texture, a weave, a colour) in warm golden light, still no name"
	who := "A hint of who it is for: hands, a place or a moment of the people it serves, the thing still out of sight"
	moment := "The feeling it is for: a celebration hint (confetti, a toast, a hug), the thing still unnamed"
	reveal := "The reveal: it opens and is shown, named, with the line under the name, the launch date and the one next step"
	switch n {
	case 3:
		return []string{cover, moment, reveal}
	case 5:
		return []string{cover, detail, who, moment, reveal}
	}
	return []string{cover, detail, moment, reveal}
}

// TeaserSeriesInput creates a series.
type TeaserSeriesInput struct {
	Title     string         `json:"title"`
	Offering  map[string]any `json:"offering"`
	Audiences []string       `json:"audiences"`
	Language  string         `json:"language"`
	Parts     int            `json:"parts"`
	// StartAt is the first ad's post time; each next one follows IntervalDays later.
	StartAt      time.Time `json:"start_at"`
	IntervalDays int       `json:"interval_days"`
	Launch       string    `json:"launch"`
	Tagline      string    `json:"tagline"`
	CTA          string    `json:"cta"`
	WaitlistURL  string    `json:"waitlist_url"`
	Teaser       string    `json:"teaser"`
	// Clues are the owner's own clue lines, one per part (the last is the reveal); empty ones take
	// the default ladder.
	Clues []string `json:"clues"`
}

func (in *TeaserSeriesInput) validate(now time.Time) error {
	in.Title = strings.TrimSpace(in.Title)
	if in.Title == "" || utf8.RuneCountInString(in.Title) > 120 {
		return invalid("title is required (max 120 characters)")
	}
	if name, _ := in.Offering["name"].(string); strings.TrimSpace(name) == "" {
		return invalid("choose what the series reveals")
	}
	if in.Parts == 0 {
		in.Parts = seriesDefaultParts
	}
	if in.Parts < seriesMinParts || in.Parts > seriesMaxParts {
		return invalid(fmt.Sprintf("a series has %d to %d ads", seriesMinParts, seriesMaxParts))
	}
	if in.IntervalDays == 0 {
		in.IntervalDays = 2
	}
	if in.IntervalDays < 1 || in.IntervalDays > 14 {
		return invalid("days between ads is 1 to 14")
	}
	if in.StartAt.IsZero() || in.StartAt.Before(now) {
		in.StartAt = now.Add(24 * time.Hour).Truncate(time.Hour)
	}
	for _, f := range []*string{&in.Launch, &in.Tagline, &in.CTA, &in.Teaser, &in.WaitlistURL} {
		*f = strings.TrimSpace(*f)
		if utf8.RuneCountInString(*f) > seriesMaxText {
			return invalid(fmt.Sprintf("series texts are limited to %d characters", seriesMaxText))
		}
	}
	if in.WaitlistURL != "" && !strings.HasPrefix(in.WaitlistURL, "https://") {
		return invalid("waitlist_url must be an https link")
	}
	if len(in.Clues) > in.Parts {
		return invalid("one clue per ad at most")
	}
	for i := range in.Clues {
		if in.Clues[i] = strings.TrimSpace(in.Clues[i]); utf8.RuneCountInString(in.Clues[i]) > seriesMaxText {
			return invalid(fmt.Sprintf("each clue is limited to %d characters", seriesMaxText))
		}
	}
	if in.Teaser == "" {
		in.Teaser = "Something is coming"
	}
	return nil
}

// plan is the parts of the series in order.
func (in TeaserSeriesInput) plan(id string, loc *time.Location) []SeriesPart {
	clues := defaultClues(in.Parts)
	out := make([]SeriesPart, in.Parts)
	for i := range out {
		at := in.StartAt.Add(time.Duration(i*in.IntervalDays) * 24 * time.Hour)
		p := SeriesPart{ID: id, Index: i + 1, Total: in.Parts, Stage: SeriesClueStage, Clue: clues[i], PublishAt: at.UTC().Format(time.RFC3339),
			Launch: in.Launch, Tagline: in.Tagline, CTA: in.CTA, Waitlist: in.WaitlistURL, Teaser: in.Teaser}
		if i < len(in.Clues) && in.Clues[i] != "" {
			p.Clue = in.Clues[i]
		}
		if i == in.Parts-1 {
			p.Stage = SeriesRevealStage
		}
		out[i] = p
	}
	for i := 0; i < len(out)-1; i++ {
		day := in.StartAt.Add(time.Duration((i+1)*in.IntervalDays) * 24 * time.Hour).In(loc).Format("Mon 2 Jan")
		if out[i+1].Stage == SeriesRevealStage {
			out[i].Next = "The reveal on " + day
		} else {
			out[i].Next = fmt.Sprintf("Clue %d on %s", i+2, day)
		}
	}
	return out
}

// partTitle names a part's brief.
func partTitle(title string, p SeriesPart) string {
	if p.Stage == SeriesRevealStage {
		return title + ": the reveal"
	}
	return fmt.Sprintf("%s: clue %d of %d", title, p.Index, p.Total-1)
}

// CreateTeaserSeries makes the briefs of a series, in order. The clues are awareness ads; the
// reveal asks for the one next step (leads when there is a waitlist).
func (s *Service) CreateTeaserSeries(ctx context.Context, tenantID uuid.UUID, createdBy *uuid.UUID, in TeaserSeriesInput) ([]*ent.CreativeBrief, error) {
	if err := in.validate(time.Now()); err != nil {
		return nil, err
	}
	// Growth and up (owner, 2026-12-03; studio_gate.go).
	if err := s.CheckStudioFeature(ctx, tenantID, FeatureTeaserSeries); err != nil {
		return nil, err
	}
	id := uuid.NewString()
	// The "next" lines ("Clue 2 on Friday 18:00") are in the business's own time zone.
	var tenant *ent.Tenant
	if t, err := s.db.Tenant.Get(ctx, tenantID); err == nil {
		tenant = t
	}
	parts := in.plan(id, leadresponse.TenantLocation(tenant))
	out := make([]*ent.CreativeBrief, 0, len(parts))
	for _, p := range parts {
		title, objective := partTitle(in.Title, p), "awareness"
		if p.Stage == SeriesRevealStage && (p.Waitlist != "" || p.CTA != "") {
			objective = "leads"
		}
		lang := in.Language
		bi := BriefInput{Title: &title, Offering: in.Offering, Objective: &objective, Audiences: in.Audiences,
			Metadata: map[string]any{MetaSeries: p}}
		if lang != "" {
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

// seriesVideoDefaults fits a series ad's video to the series: 9:16, 6 to 15 seconds (10 for a
// clue, 15 for the reveal when unset), the clue or reveal template, and a clue's end card shows a
// question and the next date, never the product.
func seriesVideoDefaults(in *VideoAdInput, s *SeriesPart) {
	if s == nil {
		return
	}
	if s.Kind == SeriesKindStory {
		storyVideoDefaults(in, s)
		return
	}
	if in.Format == "" {
		in.Format = "1080x1920"
	}
	if in.Seconds < seriesMinSeconds || in.Seconds > seriesMaxSeconds {
		in.Seconds = seriesClueSeconds
		if s.Stage == SeriesRevealStage {
			in.Seconds = seriesRevealSeconds
		}
	}
	in.Approach = "teaser-clue"
	if s.Stage == SeriesRevealStage {
		in.Approach = "teaser-reveal"
		if in.Subline == "" {
			in.Subline = firstNonEmpty(s.Tagline, s.Launch)
		}
		if in.CTA == "" {
			in.CTA = s.CTA
		}
		return
	}
	// The price is cleared on the card itself (CreateVideoAd): an empty one would fall back to the catalogue's.
	in.Headline, in.Price = firstNonEmpty(s.Teaser, "Something is coming"), ""
	if in.Subline == "" {
		in.Subline = s.Next
	}
	if in.CTA == "" {
		in.CTA = "Follow us for the next clue"
	}
}

// seriesScript is the series part as the script writer reads it (marketflow-ai team.SeriesPart).
func seriesScript(s *SeriesPart) map[string]any {
	if s == nil {
		return nil
	}
	out := map[string]any{"index": s.Index, "total": s.Total, "stage": s.Stage, "clue": s.Clue, "next": s.Next,
		"launch": s.Launch, "tagline": s.Tagline, "cta": firstNonEmpty(s.CTA, s.Waitlist), "teaser": s.Teaser}
	if s.Kind != "" {
		out["kind"] = s.Kind
	}
	if s.Story != nil {
		out["story"] = s.Story
	}
	return out
}

// TeaserSeries handles POST /api/v1/creative/teaser-series: the briefs of a new teaser series,
// clues first and the reveal last, each with its planned post time.
// @Summary Create a teaser series (3 to 5 linked ads)
// @Tags Creative
// @Accept json
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param request body TeaserSeriesInput true "Series"
// @Success 201 {object} map[string]interface{}
// @Failure 400 {object} httpapi.ErrorResponse
// @Security bearerAuth
// @Router /creative/teaser-series [post]
func (h *Handler) TeaserSeries(w http.ResponseWriter, r *http.Request) {
	tid, ok := tenantOf(w, r)
	if !ok {
		return
	}
	var in TeaserSeriesInput
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&in); err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_body", "invalid json", nil)
		return
	}
	briefs, err := h.svc.CreateTeaserSeries(r.Context(), tid, briefCreator(r, nil), in)
	if err != nil {
		h.fail(w, err)
		return
	}
	httpapi.JSON(w, http.StatusCreated, map[string]any{"briefs": briefs})
}
