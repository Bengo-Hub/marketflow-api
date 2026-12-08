package presence

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/modules/tenant/metastore"
	"github.com/bengobox/marketflow-api/internal/platform/fieldsuggest"
)

// The bios, in three lengths, are MarketFlow's (tenant metadata presence_bios). marketflow-ai's
// field writer drafts them under the marketing laws (compliance.PromptRules); a draft is never
// used anywhere until the owner approves it, possibly after editing. Each approval is a new
// version; the last few approved texts are kept so one can be put back.

// MetaBios is the tenant metadata key of the bios.
const MetaBios = "presence_bios"

// Lengths and their limits: short fits a TikTok bio, medium an Instagram bio, long a Business
// Profile description (750); YouTube and Facebook take more.
const (
	Short  = "short"
	Medium = "medium"
	Long   = "long"
)

// Limits are the most characters each length may have.
var Limits = map[string]int{Short: 80, Medium: 150, Long: 750}

// writerFields are marketflow-ai's field names for each length.
var writerFields = map[string]string{Short: "presence_bio_short", Medium: "presence_bio_medium", Long: "presence_bio_long"}

// keepApproved is how many earlier approved texts each length keeps.
const keepApproved = 3

// BioVersion is one approved text.
type BioVersion struct {
	Text    string    `json:"text"`
	Version int       `json:"version"`
	By      string    `json:"by,omitempty"`
	At      time.Time `json:"at"`
}

// Bio is one length: the approved text, an unapproved draft and the earlier approved texts.
type Bio struct {
	Approved *BioVersion  `json:"approved,omitempty"`
	Draft    string       `json:"draft,omitempty"`
	History  []BioVersion `json:"history,omitempty"`
	Limit    int          `json:"limit"`
}

// Bios are the three lengths.
type Bios map[string]*Bio

// Errors.
var (
	ErrLength  = errors.New("unknown bio length; use short, medium or long")
	ErrTooLong = errors.New("the text is longer than this platform allows")
	ErrEmpty   = errors.New("the text is empty")
)

// ReadBios reads the bios from tenant metadata, every length present.
func ReadBios(t *ent.Tenant) Bios {
	out := Bios{}
	raw, _ := t.Metadata[MetaBios].(map[string]any)
	for l, limit := range Limits {
		b := &Bio{Limit: limit}
		if m, ok := raw[l].(map[string]any); ok {
			b.Draft, _ = m["draft"].(string)
			if a, ok := m["approved"].(map[string]any); ok {
				v := versionOf(a)
				b.Approved = &v
			}
			if hs, ok := m["history"].([]any); ok {
				for _, h := range hs {
					if hm, ok := h.(map[string]any); ok {
						b.History = append(b.History, versionOf(hm))
					}
				}
			}
		}
		out[l] = b
	}
	return out
}

func versionOf(m map[string]any) BioVersion {
	v := BioVersion{}
	v.Text, _ = m["text"].(string)
	v.By, _ = m["by"].(string)
	if n, ok := m["version"].(float64); ok {
		v.Version = int(n)
	}
	if s, ok := m["at"].(string); ok {
		v.At, _ = time.Parse(time.RFC3339, s)
	}
	return v
}

// Text is the approved text of a length, "" without one.
func (b Bios) Text(length string) string {
	if x := b[length]; x != nil && x.Approved != nil {
		return x.Approved.Text
	}
	return ""
}

// Approve makes text the approved version of a length (a new version; the old one goes to history)
// and clears the draft.
func (b Bios) Approve(length, text, by string, now time.Time) error {
	x, ok := b[length]
	if !ok {
		return ErrLength
	}
	text = strings.Join(strings.Fields(text), " ")
	if length == Long {
		text = strings.TrimSpace(text)
	}
	switch {
	case text == "":
		return ErrEmpty
	case utf8.RuneCountInString(text) > x.Limit:
		return fmt.Errorf("%w (%d characters, at most %d)", ErrTooLong, utf8.RuneCountInString(text), x.Limit)
	}
	next := 1
	if x.Approved != nil {
		next = x.Approved.Version + 1
		x.History = append([]BioVersion{*x.Approved}, x.History...)
		if len(x.History) > keepApproved {
			x.History = x.History[:keepApproved]
		}
	}
	x.Approved = &BioVersion{Text: text, Version: next, By: by, At: now.UTC()}
	x.Draft = ""
	return nil
}

// save writes the bios to tenant metadata in one key.
func saveBios(ctx context.Context, db *ent.Client, tid uuid.UUID, b Bios) error {
	return metastore.SetKeys(ctx, db, tid, map[string]any{MetaBios: b})
}

// Draft asks the writer for each length and keeps the result as the draft. form holds the facts
// the writer reads (name, offers, town, link). A length the writer refuses keeps its old draft;
// the error says which failed.
func Draft(ctx context.Context, w *fieldsuggest.Client, tid uuid.UUID, b Bios, lengths []string, form map[string]string) error {
	var failed []string
	for _, l := range lengths {
		x, ok := b[l]
		if !ok {
			return ErrLength
		}
		out, err := w.Suggest(ctx, tid, writerFields[l], form)
		text := strings.TrimSpace(out.Text)
		if err != nil || text == "" || utf8.RuneCountInString(text) > x.Limit {
			failed = append(failed, l)
			continue
		}
		x.Draft = text
	}
	if len(failed) > 0 {
		return fmt.Errorf("the writer gave no usable %s bio; write it yourself or try again", strings.Join(failed, " and "))
	}
	return nil
}
