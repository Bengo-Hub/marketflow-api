package creative

import (
	"context"
	"net/url"
	"testing"

	"github.com/bengobox/marketflow-api/internal/modules/brandimages"
)

func TestFeaturedProductPicturesAreRecognisedOnThePortalOnly(t *testing.T) {
	portal, _ := url.Parse("https://marketflow.codevertexafrica.com")
	for _, c := range []struct {
		link string
		want string
	}{
		{"https://marketflow.codevertexafrica.com/images/public-profile/featured-products/aloe-gel.webp", "https://marketflow.codevertexafrica.com/images/public-profile/featured-products/aloe-gel.webp"},
		{"https://marketflow.codevertexafrica.com/_next/image?url=%2Fimages%2Fpublic-profile%2Ffeatured-products%2Fargi.png&w=1080&q=75", "https://marketflow.codevertexafrica.com/images/public-profile/featured-products/argi.png"},
		{"https://elsewhere.example.com/images/public-profile/featured-products/aloe-gel.webp", ""},
		{"https://marketflow.codevertexafrica.com/images/public-profile/other/aloe.webp", ""},
		{"https://marketflow.codevertexafrica.com/images/public-profile/featured-products/", ""},
		{"https://marketflow.codevertexafrica.com/images/public-profile/featured-products/../../x.png", ""},
	} {
		sf, ok := featuredFile(portal, c.link)
		if (c.want == "") == ok || (ok && (sf.URL != c.want || sf.Source != brandimages.SharedFeatured)) {
			t.Errorf("%s: got %+v %v, want %q", c.link, sf, ok, c.want)
		}
	}
	if _, ok := featuredFile(nil, "https://marketflow.codevertexafrica.com/images/public-profile/featured-products/a.png"); ok {
		t.Error("no portal, nothing shared")
	}
	// Without a database only the featured pictures are known.
	look := SharedFiles(nil, "https://marketflow.codevertexafrica.com/")
	if _, ok := look(context.Background(), "https://marketflow.codevertexafrica.com/images/public-profile/featured-products/a.png", ""); !ok {
		t.Error("featured picture not recognised through the lookup")
	}
}
