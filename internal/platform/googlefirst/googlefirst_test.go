package googlefirst

import (
	"reflect"
	"strconv"
	"testing"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/modules/brandimages"
)

func TestSwitchOn(t *testing.T) {
	for v, want := range map[string]bool{"on": true, " ON ": true, "true": true, "off": false, "0": false} {
		if switchOn(v, !want) != want {
			t.Errorf("switchOn(%q) want %v", v, want)
		}
	}
	if !switchOn("", true) || switchOn("maybe", false) {
		t.Fatal("an empty or unknown value is the default")
	}
}

// Every photo goes, people included, up to Google's 20; with people off a consent picture stays out.
func TestPictureKeys(t *testing.T) {
	tid := uuid.New()
	var imgs []any
	for i := 0; i < 23; i++ {
		imgs = append(imgs, map[string]any{"id": "i" + strconv.Itoa(i), "key": brandimages.Prefix(tid) + "p" + strconv.Itoa(i) + ".jpg"})
	}
	imgs = append(imgs[:2], append([]any{map[string]any{"id": "shot", "key": brandimages.Prefix(tid) + "s.png", "kind": brandimages.KindScreenshot}}, imgs[2:]...)...)
	meta := map[string]any{brandimages.MetadataKey: imgs, brandimages.FacesKey: []any{map[string]any{"id": "f1", "image_id": "i0"}}}
	all := PictureKeys(meta, tid, true)
	if len(all) != MaxPictures || all[0] != brandimages.Prefix(tid)+"p0.jpg" {
		t.Fatalf("all pictures, people included, at most %d: %v", MaxPictures, all)
	}
	for _, k := range all {
		if k == brandimages.Prefix(tid)+"s.png" {
			t.Fatal("a screenshot is not a picture")
		}
	}
	none := PictureKeys(meta, tid, false)
	if none[0] != brandimages.Prefix(tid)+"p1.jpg" {
		t.Fatalf("the consent picture stays out: %v", none[:2])
	}
	if !reflect.DeepEqual(PictureKeys(nil, tid, true), []string(nil)) {
		t.Fatal("no pictures")
	}
}
