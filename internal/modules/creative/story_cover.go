package creative

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/creativeversion"
	"github.com/bengobox/marketflow-api/internal/httpapi"
	"github.com/bengobox/marketflow-api/internal/modules/learning"
)

// Story series covers (drama-grade ads, Phase 5). A series cover and an episode cover are posters
// made from the cast key art: the generated stills of the episode's storyboard, which show the
// series' cast, are the poster's reference pictures. The words are the compositor's, never the
// image model's: an episode cover carries its cliffhanger line, the series cover the premise. The
// headline is picked from a few variants by the same hook scorer the video hooks use
// (marketflow-ai). A cover is an ordinary poster version: the same plan feature, quote, charge,
// daily cap and review.

// Cover scopes.
const (
	CoverSeries  = "series"
	CoverEpisode = "episode"
)

// Poster metadata of a cover.
const (
	metaHeadlineVariants = "headline_variants"
	metaHeadlineScores   = "headline_scores"
	metaCover            = "cover"
)

// maxCoverStills is how many key art stills a cover takes as references.
const maxCoverStills = 3

// maxCoverLine is the longest line a cover carries.
const maxCoverLine = 90

// StoryCoverInput asks for one cover.
type StoryCoverInput struct {
	Scope  string `json:"scope"`  // series | episode
	Tier   string `json:"tier"`   // standard | premium
	Format string `json:"format"` // poster format, 4:5 by default
}

// coverWords are a cover's headline variants, subline and button.
type coverWords struct {
	Variants []string
	Subline  string
	CTA      string
}

// storyCoverWords writes a cover's words from the series part, the hook the episode opens on and
// the line it ends on. The finale's last line would give the ending away, so its cover never has it.
func storyCoverWords(scope, seriesTitle string, p *SeriesPart, hook, cliffhanger string) coverWords {
	var w coverWords
	add := func(s string) {
		s = strings.TrimSpace(s)
		if s == "" || utf8.RuneCountInString(s) > maxCoverLine {
			return
		}
		for _, x := range w.Variants {
			if strings.EqualFold(x, s) {
				return
			}
		}
		w.Variants = append(w.Variants, s)
	}
	premise := ""
	if p.Story != nil {
		premise = firstSentence(p.Story.Premise)
	}
	if scope == CoverSeries {
		add(seriesTitle)
		add(premise)
		add(hook)
		w.Subline = fmt.Sprintf("A story in %d episodes", p.Total)
		w.CTA = "Watch episode 1"
		return w
	}
	add(p.Clue)
	add(hook)
	add(fmt.Sprintf("Episode %d: %s", p.Index, seriesTitle))
	switch {
	case p.Stage == StoryFinaleStage:
		w.Subline, w.CTA = "The finale", p.CTA
	default:
		w.Subline, w.CTA = firstNonEmpty(cliffhanger, p.Next), fmt.Sprintf("Watch episode %d", p.Index)
	}
	return w
}

// firstSentence is the first sentence of s with its end mark, capped at 90 characters.
func firstSentence(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexAny(s, ".?!"); i >= 0 {
		s = s[:i+1]
	}
	if r := []rune(s); len(r) > 90 {
		s = string(r[:90])
	}
	return s
}

// seriesTitleOf is the series title from an episode brief's title ("Title: episode 2 of 5").
func seriesTitleOf(briefTitle string) string {
	if i := strings.Index(strings.ToLower(briefTitle), ": episode"); i > 0 {
		return strings.TrimSpace(briefTitle[:i])
	}
	return strings.TrimSpace(briefTitle)
}

// coverPrompt is the key art scene: the cast as the bible describes them, in the genre's mood.
func coverPrompt(p *SeriesPart, fromStills bool) string {
	var b strings.Builder
	genre := "drama"
	if p.Story != nil && p.Story.Genre != "" {
		genre = p.Story.Genre
	}
	fmt.Fprintf(&b, "Cinematic key art for a short %s series, like a streaming show's cover", genre)
	if p.Story != nil {
		var cast []string
		for _, c := range p.Story.Cast {
			line := strings.TrimSpace(c.Name + ", " + c.Role)
			if c.Look != "" {
				line += ", " + c.Look
			}
			cast = append(cast, line)
		}
		if len(cast) > 0 {
			fmt.Fprintf(&b, ". The characters: %s", strings.Join(cast, "; "))
		}
		if prem := firstSentence(p.Story.Premise); prem != "" {
			fmt.Fprintf(&b, ". The story: %s", prem)
		}
	}
	if fromStills {
		b.WriteString(". Keep the same people as in the reference pictures")
	}
	b.WriteString(". Dramatic light, tension in the faces, room at the bottom for the title")
	return b.String()
}

// coverStills are the key art references: the generated stills of the episode's latest storyboard
// (without the logo the scene clip may carry), at most maxCoverStills.
func coverStills(versions []*ent.CreativeVersion) []string {
	for _, v := range versions {
		sb, ok := v.Metadata["storyboard"].(map[string]any)
		if !ok {
			continue
		}
		var out []string
		list, _ := sb["stills"].([]any)
		for _, e := range list {
			m, _ := e.(map[string]any)
			if m == nil || str(m["source"]) != "generated" {
				continue
			}
			u := str(m["plain_url"])
			if u == "" {
				u = str(m["url"])
			}
			if strings.HasPrefix(u, "https://") || strings.HasPrefix(u, "http://") {
				out = append(out, u)
			}
			if len(out) == maxCoverStills {
				break
			}
		}
		if len(out) > 0 {
			return out
		}
	}
	return nil
}

// MakeStoryCover queues a cover poster for a story series episode brief (its own cover) or for the
// whole series (scope series, made on the episode's brief).
func (s *Service) MakeStoryCover(ctx context.Context, tenantID, briefID uuid.UUID, in StoryCoverInput) (*ent.CreativeVersion, error) {
	if in.Scope == "" {
		in.Scope = CoverEpisode
	}
	if in.Scope != CoverSeries && in.Scope != CoverEpisode {
		return nil, invalid("scope must be series or episode")
	}
	b, err := s.brief(ctx, tenantID, briefID)
	if err != nil {
		return nil, err
	}
	part := SeriesOf(b.Metadata)
	if part == nil || part.Kind != SeriesKindStory {
		return nil, invalid("only an episode of a story series has a cover")
	}
	versions, err := s.db.CreativeVersion.Query().
		Where(creativeversion.TenantID(tenantID), creativeversion.BriefID(briefID), creativeversion.KindEQ(KindVideoAd)).
		Order(ent.Desc(creativeversion.FieldVersionNo)).Limit(10).All(ctx)
	if err != nil {
		return nil, err
	}
	hook, cliffhanger := "", ""
	if len(versions) > 0 {
		hook, cliffhanger = stripTags(learning.OpeningHook(versions[0])), cliffhangerOf(versions[0])
	}
	stills := coverStills(versions)
	words := storyCoverWords(in.Scope, seriesTitleOf(b.Title), part, hook, cliffhanger)
	if len(words.Variants) == 0 {
		return nil, invalid("the series has no title or line for a cover")
	}
	carry := map[string]any{metaHeadlineVariants: words.Variants,
		metaCover: map[string]any{"scope": in.Scope, "series_id": part.ID, "index": part.Index}}
	return s.createPoster(ctx, tenantID, briefID, VersionInput{Prompt: coverPrompt(part, len(stills) > 0), Format: in.Format, Tier: in.Tier,
		Headline: words.Variants[0], Subline: words.Subline, CTA: words.CTA, PhotoURLs: stills, Layout: "teaser"}, carry)
}

// cliffhangerOf is the line an episode ends on: the last sentence before its end card, "" without
// a script or when the line is too long for a cover.
func cliffhangerOf(v *ent.CreativeVersion) string {
	script, err := scriptOf(v)
	if err != nil {
		return ""
	}
	for i := len(script.Scenes) - 1; i >= 0; i-- {
		sc := script.Scenes[i]
		if sc.Shot == "end_card" {
			continue
		}
		line := stripTags(firstNonEmpty(sc.Voiceover, sc.Caption))
		if j := strings.LastIndexAny(strings.TrimRight(line, ".?! "), ".?!"); j >= 0 {
			line = strings.TrimSpace(line[j+1:])
		}
		if line == "" {
			continue
		}
		if utf8.RuneCountInString(line) > maxCoverLine {
			return ""
		}
		return line
	}
	return ""
}

// StoryCover handles POST /api/v1/creative/briefs/{id}/story-cover {scope, tier, format}.
// @Summary Make a story series or episode cover poster
// @Description A poster from the cast key art (the episode storyboard's stills) with the
// @Description compositor's words: the best scored headline and the cliffhanger line.
// @Tags Creative
// @Accept json
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param id path string true "Episode brief UUID"
// @Param body body StoryCoverInput true "Cover choices"
// @Success 201 {object} map[string]interface{}
// @Failure 400 {object} httpapi.ErrorResponse
// @Failure 402 {object} httpapi.ErrorResponse
// @Failure 403 {object} httpapi.ErrorResponse
// @Security bearerAuth
// @Router /creative/briefs/{id}/story-cover [post]
func (h *Handler) StoryCover(w http.ResponseWriter, r *http.Request) {
	tid, ok := tenantOf(w, r)
	if !ok {
		return
	}
	id, ok := idParam(w, r)
	if !ok {
		return
	}
	var in StoryCoverInput
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&in); err != nil {
		httpapi.Error(w, http.StatusBadRequest, "invalid_body", "invalid json", nil)
		return
	}
	v, err := h.svc.MakeStoryCover(r.Context(), tid, id, in)
	if err != nil {
		h.fail(w, err)
		return
	}
	httpapi.JSON(w, http.StatusCreated, v)
}
