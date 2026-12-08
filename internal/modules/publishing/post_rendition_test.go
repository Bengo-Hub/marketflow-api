package publishing

import "testing"

func TestRenditionPerChannel(t *testing.T) {
	wide := Video{URL: "v.mp4", Width: 1920, Height: 1080}
	if r := renditionFor(TikTok, wide, "", true, false); r.Kind != RenditionVertical || r.Width != 1080 || r.Height != 1920 {
		t.Errorf("TikTok gets the 9:16 copy: %+v", r)
	}
	if r := renditionFor(TikTok, wide, "", false, false); r.Kind != RenditionOriginal {
		t.Errorf("no copy can be made: %+v", r)
	}
	tall := Video{URL: "v.mp4", Width: 1080, Height: 1920}
	if r := renditionFor(Instagram, tall, "", true, false); r.Kind != RenditionOriginal {
		t.Errorf("a vertical video goes as it is: %+v", r)
	}
	if n, limit := captionLength(TikTok, "Hi 😀"); n != 5 || limit != 2200 {
		t.Errorf("TikTok counts UTF-16 units: %d %d", n, limit)
	}
	if n, limit := captionLength(Facebook, "Hi 😀"); n != 4 || limit != 0 {
		t.Errorf("Facebook: %d %d", n, limit)
	}
}
