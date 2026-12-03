package creative

import (
	"context"
	"encoding/json"
	"net/http"
	"regexp"
	"strings"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/httpapi"
)

// Text cards (owner, 2026-12-03): a team post with no picture, such as a text-only Facebook post,
// becomes a branded card drawn by marketflow-ai (media/compose.go: the brand's colours and logo,
// the post's words, the poster legibility rules), with no image model and no charge. It is a
// poster version (metadata text_card), so it is approved and posted like any poster through the
// picture path (Facebook /photos, Instagram image). The owner still presses Post.

// MetaTextCard marks a poster version that is a text card.
const MetaTextCard = "text_card"

// textCardFormat is 4:5, which both Facebook and Instagram take as a picture.
const textCardFormat = "1080x1350"

var (
	cardURL     = regexp.MustCompile(`https?://\S+`)
	cardHashtag = regexp.MustCompile(`(^|\s)#[\pL\pN_]+`)
	cardSpaces  = regexp.MustCompile(`[ \t]+`)
)

// textCardWords takes a card's headline and subline from a post: its first line (or first
// sentence of a long one) is the headline and the next line the subline, without links or
// hashtags, which stay in the caption.
func textCardWords(caption string) (headline, subline string) {
	var lines []string
	for _, l := range strings.Split(caption, "\n") {
		l = cardHashtag.ReplaceAllString(cardURL.ReplaceAllString(l, ""), "")
		l = strings.TrimSpace(cardSpaces.ReplaceAllString(l, " "))
		if l != "" {
			lines = append(lines, l)
		}
	}
	if len(lines) == 0 {
		return "", ""
	}
	headline = lines[0]
	rest := ""
	if len(lines) > 1 {
		rest = lines[1]
	}
	if len([]rune(headline)) > maxCopyLen {
		// A long first line: its first sentence leads, the rest goes under it.
		if i := strings.IndexAny(headline, ".!?"); i > 0 && i < maxCopyLen {
			rest = strings.TrimSpace(headline[i+1:])
			headline = headline[:i+1]
		}
	}
	return clipCardLine(headline), clipCardLine(rest)
}

// clipCardLine keeps a line within maxCopyLen characters, cut at a word.
func clipCardLine(s string) string {
	r := []rune(strings.TrimSpace(s))
	if len(r) <= maxCopyLen {
		return string(r)
	}
	cut := string(r[:maxCopyLen-1])
	if i := strings.LastIndex(cut, " "); i > maxCopyLen/2 {
		cut = cut[:i]
	}
	return strings.TrimSpace(cut) + "…"
}

// TextCardInput is the words for a card; empty fields come from the brief's team post.
type TextCardInput struct {
	Headline string `json:"headline,omitempty"`
	Subline  string `json:"subline,omitempty"`
	CTA      string `json:"cta,omitempty"`
}

// CreateTextCard queues a free text card for a brief: the post's words, or the ones given.
func (s *Service) CreateTextCard(ctx context.Context, tenantID, briefID uuid.UUID, in TextCardInput) (*ent.CreativeVersion, error) {
	brief, err := s.brief(ctx, tenantID, briefID)
	if err != nil {
		return nil, err
	}
	h, sub := strings.TrimSpace(in.Headline), strings.TrimSpace(in.Subline)
	if h == "" {
		seed, _ := brief.Metadata["post_seed"].(map[string]any)
		h, sub = textCardWords(str(seed["caption"]))
		if h == "" {
			h = brief.Title
		}
	}
	for _, f := range []string{h, sub, in.CTA} {
		if len([]rune(f)) > maxCopyLen {
			return nil, invalid("text card lines are limited to the poster's length per line")
		}
	}
	if strings.TrimSpace(h) == "" {
		return nil, invalid("a text card needs words: the post's caption or a headline")
	}
	if err := s.checkLiveDrafts(ctx, tenantID); err != nil {
		return nil, err
	}
	copyFields := map[string]any{"headline": h, "subline": sub, "cta": strings.TrimSpace(in.CTA)}
	return s.insertVersion(ctx, tenantID, briefID, nil, KindPoster, "standard", textCardFormat, copyFields,
		map[string]any{MetaTextCard: true})
}

// TextCard handles POST /api/v1/creative/briefs/{id}/text-card: a free branded text card for a
// post with no picture, made in the background like a poster.
// @Summary Make a text card for a post with no picture
// @Description The post's words on the brand's colours and logo, drawn without an image model and without a charge. It is a poster version: approve it, then post it to Facebook or Instagram as a picture.
// @Tags Creative
// @Accept json
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param id path string true "Brief ID"
// @Param request body TextCardInput false "Words (default: the team post's)"
// @Success 202 {object} map[string]interface{}
// @Failure 400 {object} httpapi.ErrorResponse
// @Security bearerAuth
// @Router /creative/briefs/{id}/text-card [post]
func (h *Handler) TextCard(w http.ResponseWriter, r *http.Request) {
	tid, ok := tenantOf(w, r)
	if !ok {
		return
	}
	id, ok := idParam(w, r)
	if !ok {
		return
	}
	var in TextCardInput
	if r.ContentLength != 0 {
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&in); err != nil {
			httpapi.Error(w, http.StatusBadRequest, "invalid_body", "invalid json", nil)
			return
		}
	}
	v, err := h.svc.CreateTextCard(r.Context(), tid, id, in)
	if err != nil {
		h.fail(w, err)
		return
	}
	httpapi.JSON(w, http.StatusAccepted, v)
}
