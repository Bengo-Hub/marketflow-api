package creative

import (
	"reflect"
	"testing"
)

// A video ad made without the picker takes the picker's ticked pictures and clip, in order.
func TestPreselectedLinks(t *testing.T) {
	c := AssetCandidates{Candidates: []AssetCandidate{
		{URL: "https://site/pos-cafe-scene.webp", Preselected: true},
		{URL: "https://pool/pos-mpesa-stk-push-demo.mp4", Kind: "clip", Preselected: true},
		{URL: "https://brand/generic.webp"},
		{URL: "https://site/pos-receipt.webp", Preselected: true},
	}}
	photos, clips := preselectedLinks(c)
	if !reflect.DeepEqual(photos, []string{"https://site/pos-cafe-scene.webp", "https://site/pos-receipt.webp"}) ||
		!reflect.DeepEqual(clips, []string{"https://pool/pos-mpesa-stk-push-demo.mp4"}) {
		t.Fatalf("photos %v clips %v", photos, clips)
	}
}
