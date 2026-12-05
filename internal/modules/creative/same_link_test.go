package creative

import "testing"

// A website picture through Next.js's image proxy is the same as its file at any width.
func TestSameLinkNextImage(t *testing.T) {
	a := sameLink("https://hadiafrica.com/_next/image?url=%2Fimages%2Fweddings%2Fa.webp&w=640&q=75")
	b := sameLink("https://hadiafrica.com/_next/image?url=%2Fimages%2Fweddings%2Fa.webp&w=1920&q=75")
	c := sameLink("https://hadiafrica.com/images/weddings/a.webp")
	if a != b || a != c {
		t.Fatalf("not the same picture: %q %q %q", a, b, c)
	}
	if sameLink("https://hadiafrica.com/images/weddings/b.webp") == c {
		t.Fatal("different pictures matched")
	}
}
