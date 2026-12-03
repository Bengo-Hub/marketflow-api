package creative

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/modules/brandimages"
)

// fakeKeeper keeps every link it is given under "k:<source id>" unless told to fail it.
type fakeKeeper struct {
	mu   sync.Mutex
	got  []brandimages.LinkedOrigin
	fail map[string]bool
}

func (f *fakeKeeper) KeepLinked(_ context.Context, _ uuid.UUID, link string, o brandimages.LinkedOrigin) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.got = append(f.got, o)
	if f.fail[link] {
		return "", errors.New("gone")
	}
	return "k:" + o.SourceID, nil
}

func TestSocialSourceIDIsLasting(t *testing.T) {
	cases := map[string]string{
		"https://scontent-jnb2-1.xx.fbcdn.net/v/t39.30808-6/123_n.jpg?oh=abc&oe=1": "facebook:/v/t39.30808-6/123_n.jpg",
		"https://scontent.cdninstagram.com/v/t51/456_n.jpg?sig=x":                  "instagram:/v/t51/456_n.jpg",
		"https://fbcdn.net.evil.example.com/a.jpg":                                 "",
		"https://shop.example.com/a.jpg":                                           "",
		"https://scontent.xx.fbcdn.net/":                                           "",
	}
	for link, want := range cases {
		if got := socialSourceID(link); got != want {
			t.Errorf("socialSourceID(%q) = %q, want %q", link, got, want)
		}
	}
}

// A stock photo is kept only when the brief lists it (its credit is known); a social CDN link always.
func TestLinkedOriginStockAndSocial(t *testing.T) {
	stock := []StockPhoto{{ID: "pexels:7", URL: "https://images.pexels.com/photos/7/a.jpeg?w=1200", Provider: StockPexels,
		Photographer: "Ann", Licence: "Pexels License", Alt: "a market"}}
	o, ok := linkedOrigin("https://IMAGES.pexels.com/photos/7/a.jpeg?w=1200", stock)
	if !ok || o.From != brandimages.LinkedStock || o.SourceID != "pexels:7" || o.Credit == nil || o.Credit.Photographer != "Ann" || o.Caption != "a market" {
		t.Fatalf("stock origin = %+v, %v", o, ok)
	}
	if _, ok := linkedOrigin("https://images.pexels.com/photos/9/b.jpeg", stock); ok {
		t.Fatal("a stock link the brief does not list was kept")
	}
	if o, ok := linkedOrigin("https://scontent.xx.fbcdn.net/v/1.jpg?oe=2", nil); !ok || o.From != brandimages.LinkedSocial {
		t.Fatalf("social origin = %+v, %v", o, ok)
	}
	if _, ok := linkedOrigin("https://shop.example.com/a.jpg", stock); ok {
		t.Fatal("a website picture was kept")
	}
}

// Ticked social and stock pictures become stored keys in the order ticked; other links stay, and a
// copy that fails leaves its link.
func TestKeepLinkedPicturesSplitsLinks(t *testing.T) {
	k := &fakeKeeper{fail: map[string]bool{"https://scontent.xx.fbcdn.net/v/gone.jpg?oe=1": true}}
	s := &Service{logger: zap.NewNop(), keeper: k}
	brief := &ent.CreativeBrief{Metadata: map[string]any{metaStockPictures: []any{
		map[string]any{"id": "unsplash:x", "url": "https://images.unsplash.com/photo-x?w=1080", "provider": "unsplash", "photographer": "Bo"}}}}
	photos := []string{
		"https://inv.example.com/1.jpg",
		"https://images.unsplash.com/photo-x?w=1080",
		"https://scontent.xx.fbcdn.net/v/gone.jpg?oe=1",
		"https://scontent.cdninstagram.com/v/p.jpg?sig=1",
		"https://scontent.cdninstagram.com/v/p.jpg?sig=2", // the same picture twice
	}
	rest, keys := s.keepLinkedPictures(context.Background(), uuid.New(), brief, photos)
	if len(rest) != 2 || rest[0] != photos[0] || rest[1] != photos[2] {
		t.Fatalf("rest = %v", rest)
	}
	if len(keys) != 2 || keys[0] != "k:unsplash:x" || keys[1] != "k:instagram:/v/p.jpg" {
		t.Fatalf("keys = %v", keys)
	}

	// No keeper: nothing changes.
	rest, keys = (&Service{logger: zap.NewNop()}).keepLinkedPictures(context.Background(), uuid.New(), brief, photos)
	if len(rest) != len(photos) || keys != nil {
		t.Fatalf("without a keeper: %v %v", rest, keys)
	}
}

func TestKeepRulesFrom(t *testing.T) {
	if r := keepRulesFrom(nil); !r.On || r.For.Seconds() != 20 {
		t.Fatalf("defaults = %+v", r)
	}
	if r := keepRulesFrom(map[string]any{"keep_linked": false, "keep_seconds": float64(5)}); r.On || r.For.Seconds() != 5 {
		t.Fatalf("override = %+v", r)
	}
}

// A kept copy is offered at its source's place as the stored copy, once.
func TestAssembleOffersKeptCopyAtItsPlace(t *testing.T) {
	reads := pageReads{
		Stock:  []StockPhoto{{ID: "pexels:7", URL: "https://images.pexels.com/photos/7/a.jpeg", Provider: StockPexels}},
		Social: []socialPic{{URL: "https://scontent.xx.fbcdn.net/v/p.jpg?oe=9", Platform: "facebook"}},
	}
	brand := []brandPic{
		{ID: "s1", Key: "ks", LinkedID: "pexels:7", From: stockLabel},
		{ID: "f1", Key: "kf", LinkedID: "facebook:/v/p.jpg", From: socialFacebookLabel},
		{ID: "b1", Key: "kb"},
	}
	got := assembleCandidates(nil, reads, brand, defaultAssetRules, signAll)
	if len(got.Candidates) != 3 {
		t.Fatalf("candidates = %+v", got.Candidates)
	}
	st, so, br := got.Candidates[0], got.Candidates[1], got.Candidates[2]
	if st.Source != AssetFromStock || st.BrandImageID != "s1" || st.StockID != "pexels:7" || st.URL != "https://media.example.com/ks?sig=1" {
		t.Fatalf("stock = %+v", st)
	}
	if so.Source != AssetFromSocial || so.BrandImageID != "f1" {
		t.Fatalf("social = %+v", so)
	}
	if br.BrandImageID != "b1" {
		t.Fatalf("brand = %+v", br)
	}
}

func TestAppendNew(t *testing.T) {
	if got := appendNew([]string{"a", "b"}, []string{"b", "c", "c"}); len(got) != 3 || got[2] != "c" {
		t.Fatalf("appendNew = %v", got)
	}
}
