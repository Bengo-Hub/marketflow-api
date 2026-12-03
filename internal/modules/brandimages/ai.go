package brandimages

import (
	"context"
	"strings"

	"github.com/Bengo-Hub/httpware/objectstore"
	"github.com/google/uuid"
)

// Who made a stored picture, when not the business itself (Image.MadeBy).
const (
	// MadeByGoogle marks a picture Google made for a campaign (google.go).
	MadeByGoogle = "google"
	// MadeByAI marks a picture MarketFlow made with AI for an ad's offering when the business had
	// no fitting picture (owner, 2026-12-03, plan item 35). It is a photo like any other: the
	// picture picker offers it, marked Made with AI.
	MadeByAI = "ai"
)

// AIOrigin is what is known of a picture made with AI: what it shows and the offering's words.
type AIOrigin struct {
	Caption string
	Tags    []string
}

// AddMadeWithAI stores one picture made with AI (JPEG or PNG bytes) as a photo marked MadeByAI,
// with its caption and tags so the picker and a video's scene matching know what it shows.
func (s *Service) AddMadeWithAI(ctx context.Context, tenantID uuid.UUID, data []byte, o AIOrigin) (View, error) {
	up, err := objectstore.Prepare(data, MediaType)
	if err != nil {
		return View{}, err
	}
	up.FileName = "Made with AI"
	return s.addKind(ctx, tenantID, up, origin{AI: &o}, KindUpdate{Kind: KindPhoto})
}

// aiMarks applies an AI origin to a new image.
func aiMarks(img *Image, o *AIOrigin) {
	if o == nil {
		return
	}
	img.MadeBy = MadeByAI
	caption := strings.TrimSpace(o.Caption)
	if len([]rune(caption)) > 300 {
		caption = string([]rune(caption)[:300])
	}
	img.Caption = caption
	for _, t := range o.Tags {
		if t = strings.TrimSpace(t); t != "" && len(img.Tags) < 12 {
			img.Tags = append(img.Tags, t)
		}
	}
}
