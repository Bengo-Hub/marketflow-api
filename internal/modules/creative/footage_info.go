package creative

import (
	"context"
	"math"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
)

// What is known of an ad's clips (owner 2026-12-03): the script writer used to know a clip only by
// its number, so a real place or product moment could not land on the beat the voice-over names
// it. footage_info describes each clip and, when known, the scenes inside it with their time
// ranges, so the writer can put "the street leading to the hub" exactly where the voice-over says
// the address and start the scene at that moment (ScriptScene.StartS). Any source that knows a
// clip may describe it: a brand resource pool (resource_pool.go) today, device uploads later.

// metaFootageInfo is the version metadata key holding []FootageInfo, aligned to footage_urls.
const metaFootageInfo = "footage_info"

// Bounds on what is sent, whatever a source says.
const (
	maxFootageScenes    = 12
	maxFootageName      = 120
	maxFootageDesc      = 400
	maxFootageLabel     = 80
	maxFootageSays      = 160
	maxFootageSceneTags = 8
)

// FootageScene is one moment inside a clip.
type FootageScene struct {
	StartS float64  `json:"start_s"`
	EndS   float64  `json:"end_s"`
	Label  string   `json:"label"`
	Tags   []string `json:"tags,omitempty"`
	// Says is what is heard in that moment, when the clip has a voice.
	Says string `json:"says,omitempty"`
}

// FootageInfo describes the clip at Index (1-based, the same number a scene's asset uses).
type FootageInfo struct {
	Index       int            `json:"index"`
	Name        string         `json:"name,omitempty"`
	Description string         `json:"description,omitempty"`
	Seconds     float64        `json:"seconds,omitempty"`
	HasVoice    bool           `json:"has_voice,omitempty"`
	Scenes      []FootageScene `json:"scenes,omitempty"`
}

// FootageDescriber returns what a source knows of one clip link; ok is false when it does not
// know the clip.
type FootageDescriber func(ctx context.Context, tenantID uuid.UUID, url string) (FootageInfo, bool)

// WithFootageDescriber adds a source that can say what an ad's clips show.
func (s *Service) WithFootageDescriber(d FootageDescriber) *Service {
	if d != nil {
		s.footageDescribers = append(s.footageDescribers, d)
	}
	return s
}

// describeFootage asks each describer about each clip, in order; the first that knows a clip
// wins. Clips nobody knows are left out.
func describeFootage(ctx context.Context, tenantID uuid.UUID, urls []string, describers []FootageDescriber) []FootageInfo {
	var out []FootageInfo
	for i, u := range urls {
		for _, d := range describers {
			if d == nil {
				continue
			}
			if fi, ok := d(ctx, tenantID, u); ok {
				fi.Index = i + 1
				if fi = cleanFootageInfo(fi); fi.Index > 0 {
					out = append(out, fi)
				}
				break
			}
		}
	}
	return out
}

// cleanFootageInfo trims words and drops scenes that are empty, backwards or past the clip.
func cleanFootageInfo(fi FootageInfo) FootageInfo {
	fi.Name = excerpt(strings.TrimSpace(fi.Name), maxFootageName)
	fi.Description = excerpt(strings.TrimSpace(fi.Description), maxFootageDesc)
	if fi.Seconds < 0 || math.IsNaN(fi.Seconds) || math.IsInf(fi.Seconds, 0) {
		fi.Seconds = 0
	}
	var scenes []FootageScene
	for _, s := range fi.Scenes {
		s.Label = excerpt(strings.TrimSpace(s.Label), maxFootageLabel)
		s.Says = excerpt(strings.TrimSpace(s.Says), maxFootageSays)
		if s.Label == "" || s.StartS < 0 || s.EndS <= s.StartS || (fi.Seconds > 0 && s.StartS >= fi.Seconds) {
			continue
		}
		if fi.Seconds > 0 && s.EndS > fi.Seconds {
			s.EndS = fi.Seconds
		}
		var tags []string
		for _, t := range s.Tags {
			if t = strings.TrimSpace(t); t != "" && utf8.RuneCountInString(t) <= 40 && len(tags) < maxFootageSceneTags {
				tags = append(tags, t)
			}
		}
		s.Tags = tags
		scenes = append(scenes, s)
		if len(scenes) == maxFootageScenes {
			break
		}
	}
	fi.Scenes = scenes
	return fi
}

// footageInfoOf reads a version's footage_info back from its metadata (JSON numbers and maps).
func footageInfoOf(meta map[string]any) []FootageInfo {
	list, _ := meta[metaFootageInfo].([]any)
	var out []FootageInfo
	for _, raw := range list {
		m, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		fi := FootageInfo{Index: intOf(m["index"]), Name: str(m["name"]), Description: str(m["description"]),
			Seconds: floatOf(m["seconds"]), HasVoice: m["has_voice"] == true}
		scenes, _ := m["scenes"].([]any)
		for _, rs := range scenes {
			sm, ok := rs.(map[string]any)
			if !ok {
				continue
			}
			fi.Scenes = append(fi.Scenes, FootageScene{StartS: floatOf(sm["start_s"]), EndS: floatOf(sm["end_s"]),
				Label: str(sm["label"]), Tags: strs(sm["tags"]), Says: str(sm["says"])})
		}
		if fi.Index > 0 {
			out = append(out, cleanFootageInfo(fi))
		}
	}
	return out
}

// footageInfoMeta is the metadata form of the list (nil when there is nothing to keep).
func footageInfoMeta(list []FootageInfo) []any {
	if len(list) == 0 {
		return nil
	}
	out := make([]any, 0, len(list))
	for _, fi := range list {
		scenes := make([]any, 0, len(fi.Scenes))
		for _, s := range fi.Scenes {
			sm := map[string]any{"start_s": s.StartS, "end_s": s.EndS, "label": s.Label}
			if len(s.Tags) > 0 {
				sm["tags"] = s.Tags
			}
			if s.Says != "" {
				sm["says"] = s.Says
			}
			scenes = append(scenes, sm)
		}
		m := map[string]any{"index": fi.Index}
		for k, v := range map[string]string{"name": fi.Name, "description": fi.Description} {
			if v != "" {
				m[k] = v
			}
		}
		if fi.Seconds > 0 {
			m["seconds"] = fi.Seconds
		}
		if fi.HasVoice {
			m["has_voice"] = true
		}
		if len(scenes) > 0 {
			m["scenes"] = scenes
		}
		out = append(out, m)
	}
	return out
}

// floatOf reads a JSON number.
func floatOf(v any) float64 {
	switch n := v.(type) {
	case float64:
		return n
	case int:
		return float64(n)
	case int64:
		return float64(n)
	}
	return 0
}

// cleanStartS keeps a scene's start inside its clip: only an owner_footage scene has one, never
// negative, and before the clip's end when its length is known.
func cleanStartS(sc *ScriptScene, info []FootageInfo) {
	if sc.Shot != "owner_footage" || sc.StartS <= 0 || math.IsNaN(sc.StartS) || math.IsInf(sc.StartS, 0) {
		sc.StartS = 0
		return
	}
	for _, fi := range info {
		if fi.Index == sc.Asset && fi.Seconds > 0 && sc.StartS >= fi.Seconds {
			sc.StartS = 0
		}
	}
	sc.StartS = math.Round(sc.StartS*100) / 100
}
