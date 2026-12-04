package creative

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/google/uuid"
)

func TestDescribeFootageFirstSourceWinsAndIndexesFollowTheClips(t *testing.T) {
	known := func(_ context.Context, _ uuid.UUID, url string) (FootageInfo, bool) {
		if url != "https://m.example.com/street.mp4" {
			return FootageInfo{}, false
		}
		return FootageInfo{Name: "Street to the hub", Seconds: 30.6, Scenes: []FootageScene{
			{StartS: 0, EndS: 12, Label: "ride along the main street", Tags: []string{"street", " "}},
			{StartS: 20, EndS: 10, Label: "backwards"},
			{StartS: 40, EndS: 45, Label: "past the end"},
			{StartS: 25, EndS: 40, Label: "runs past the end, cut"},
		}}, true
	}
	never := func(context.Context, uuid.UUID, string) (FootageInfo, bool) { return FootageInfo{Name: "wrong"}, true }
	got := describeFootage(context.Background(), uuid.New(), []string{"https://m.example.com/own.mp4", "https://m.example.com/street.mp4"},
		[]FootageDescriber{nil, known})
	if len(got) != 1 || got[0].Index != 2 || got[0].Name != "Street to the hub" {
		t.Fatalf("got %+v", got)
	}
	if len(got[0].Scenes) != 2 || got[0].Scenes[1].EndS != 30.6 || len(got[0].Scenes[0].Tags) != 1 {
		t.Fatalf("scenes not cleaned: %+v", got[0].Scenes)
	}
	if first := describeFootage(context.Background(), uuid.New(), []string{"https://m.example.com/street.mp4"}, []FootageDescriber{known, never}); first[0].Name != "Street to the hub" {
		t.Fatalf("the first source that knows a clip must win: %+v", first)
	}
}

func TestFootageInfoSurvivesMetadataRoundTrip(t *testing.T) {
	in := []FootageInfo{{Index: 1, Name: "Hub rooms", Seconds: 61.3, HasVoice: true,
		Scenes: []FootageScene{{StartS: 20, EndS: 30, Label: "whiteboard with code", Tags: []string{"classroom"}, Says: "Visit us"}}}}
	raw, _ := json.Marshal(map[string]any{metaFootageInfo: footageInfoMeta(in)})
	var meta map[string]any
	_ = json.Unmarshal(raw, &meta)
	out := footageInfoOf(meta)
	if len(out) != 1 || out[0].Name != "Hub rooms" || !out[0].HasVoice || out[0].Scenes[0].Says != "Visit us" || out[0].Scenes[0].StartS != 20 {
		t.Fatalf("round trip lost data: %+v", out)
	}
	if footageInfoMeta(nil) != nil || footageInfoOf(map[string]any{}) != nil {
		t.Fatal("nothing in, nothing kept")
	}
}

func TestStartSOnlyForOwnerFootageInsideTheClip(t *testing.T) {
	info := []FootageInfo{{Index: 1, Seconds: 30}}
	for _, c := range []struct {
		sc   ScriptScene
		want float64
	}{
		{ScriptScene{Shot: "owner_footage", Asset: 1, StartS: 12.345}, 12.35},
		{ScriptScene{Shot: "owner_footage", Asset: 1, StartS: 31}, 0},
		{ScriptScene{Shot: "owner_footage", Asset: 1, StartS: -2}, 0},
		{ScriptScene{Shot: "b_roll", Asset: 1, StartS: 4}, 0},
	} {
		sc := c.sc
		cleanStartS(&sc, info)
		if sc.StartS != c.want {
			t.Errorf("%+v: start %v, want %v", c.sc, sc.StartS, c.want)
		}
	}
}
