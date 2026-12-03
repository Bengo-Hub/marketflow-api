package creative

import "strings"

// Poster layouts (decisions log 164, 2026-12-03). The marketing team's poster brief names a
// layout and, for some, a few short rows; marketflow-ai's compositor draws them (media
// poster_layout.go). The words stay drawn by our compositor, never by the image model. An unknown
// layout is dropped, so the poster keeps today's band layout.

// posterLayouts are the layouts the compositor draws besides the default band.
// combo draws products with callouts and a "How to use" box from the rows; keyword_dm draws a
// paper note with "DM me the word" and the accent word as the keyword (decisions log 178).
var posterLayouts = map[string]bool{"event": true, "list": true, "benefits": true, "teaser": true, "hero": true,
	"combo": true, "keyword_dm": true}

// rowLayouts are the layouts that draw the rows.
var rowLayouts = map[string]bool{"event": true, "list": true, "benefits": true, "combo": true}

const (
	maxPosterPoints = 5
	maxPointLen     = 80
	maxAccentWord   = 40
)

// cleanPosterLayout keeps a known layout, at most 5 short non-empty rows and a one-word accent
// that appears in nothing longer than 40 characters. Rows are only kept for a layout that draws them.
func cleanPosterLayout(layout string, points []string, accent string) (string, []string, string) {
	layout = strings.ToLower(strings.TrimSpace(layout))
	switch layout {
	case "product_hero":
		layout = "hero"
	case "keyword dm", "keyword-dm", "keyworddm", "dm_keyword":
		layout = "keyword_dm"
	}
	if !posterLayouts[layout] {
		layout = ""
	}
	var rows []string
	if rowLayouts[layout] {
		for _, p := range points {
			p = strings.Join(strings.Fields(p), " ")
			if p == "" {
				continue
			}
			rows = append(rows, excerpt(p, maxPointLen))
			if len(rows) == maxPosterPoints {
				break
			}
		}
	}
	accent = strings.TrimSpace(accent)
	if len([]rune(accent)) > maxAccentWord || strings.ContainsAny(accent, "\n\r") {
		accent = ""
	}
	return layout, rows, accent
}

// setPosterLayout writes the layout fields into a version's copy, leaving out empty ones.
func setPosterLayout(copyFields map[string]any, layout string, points []string, accent string) {
	if layout != "" {
		copyFields["layout"] = layout
	}
	if len(points) > 0 {
		copyFields["points"] = points
	}
	if accent != "" {
		copyFields["accent_word"] = accent
	}
}
