package brandimages

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/Bengo-Hub/httpware/objectstore"
	"go.uber.org/zap"
)

// A ticked social or stock picture used by an ad is kept once per provider id (owner, 2026-12-03):
// a second use returns the same copy without fetching again, a stock photo keeps its credit, and
// several uses at once store one copy.
func TestKeepLinkedKeepsOneCopyPerSource(t *testing.T) {
	db := openDB(t)
	tid := seedTenant(t, db)
	ctx := context.Background()
	store, err := objectstore.New("marketflow", objectstore.Config{LocalRoot: t.TempDir(), LocalURLBase: "http://localhost/media"})
	if err != nil {
		t.Fatal(err)
	}
	var hits atomic.Int32
	pics := map[string][]byte{"/a.jpg": picture(t, 11), "/b.jpg": picture(t, 12), "/c.jpg": picture(t, 13)}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		b, ok := pics[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = w.Write(b)
	}))
	defer srv.Close()
	s := NewService(db, store, DefaultConfig(), zap.NewNop())
	s.web = srv.Client()

	credit := &Credit{Photographer: "Ann", Provider: "pexels", PageURL: "https://www.pexels.com/photo/1/", Licence: "Pexels License"}
	k1, err := s.KeepLinked(ctx, tid, srv.URL+"/a.jpg", LinkedOrigin{From: LinkedStock, SourceID: "pexels:1", Caption: "a shop", Credit: credit})
	if err != nil {
		t.Fatalf("first keep: %v", err)
	}
	if !Owned(k1, tid) {
		t.Fatalf("key %q is not the tenant's", k1)
	}
	k2, err := s.KeepLinked(ctx, tid, srv.URL+"/a.jpg?sig=new", LinkedOrigin{From: LinkedStock, SourceID: "pexels:1", Credit: credit})
	if err != nil || k2 != k1 {
		t.Fatalf("second keep = %q, %v; want %q", k2, err, k1)
	}
	if n := hits.Load(); n != 1 {
		t.Fatalf("fetches = %d, want 1 (the second use reuses the copy)", n)
	}
	img, ok := LinkedCopy(db.Tenant.GetX(ctx, tid).Metadata, tid, "pexels:1")
	if !ok || img.Credit == nil || img.Credit.Photographer != "Ann" || img.LinkedFrom != LinkedStock || img.Caption != "a shop" {
		t.Fatalf("kept copy = %+v", img)
	}
	if v := s.view(img); v.Credit == nil || v.LinkedFrom != LinkedStock {
		t.Fatalf("view lacks the credit: %+v", v)
	}

	// A link that is gone is an error: the caller keeps the link.
	if _, err := s.KeepLinked(ctx, tid, srv.URL+"/gone.jpg", LinkedOrigin{From: LinkedSocial, SourceID: "facebook:/gone.jpg"}); err == nil {
		t.Fatal("a missing picture was kept")
	}
	if _, err := s.KeepLinked(ctx, tid, srv.URL+"/b.jpg", LinkedOrigin{From: LinkedSocial}); err == nil {
		t.Fatal("a picture without an id was kept")
	}

	// Eight uses of one new picture at once: one copy, every caller gets its key.
	var wg sync.WaitGroup
	keys := make([]string, 8)
	errs := make([]error, 8)
	for i := range keys {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			keys[i], errs[i] = s.KeepLinked(ctx, tid, srv.URL+"/c.jpg", LinkedOrigin{From: LinkedSocial, SourceID: "instagram:/c.jpg"})
		}(i)
	}
	wg.Wait()
	for i := range keys {
		if errs[i] != nil || keys[i] != keys[0] {
			t.Fatalf("use %d = %q, %v; want %q", i, keys[i], errs[i], keys[0])
		}
	}
	copies := 0
	for _, im := range Read(db.Tenant.GetX(ctx, tid).Metadata) {
		if im.LinkedID == "instagram:/c.jpg" {
			copies++
		}
	}
	if copies != 1 {
		t.Fatalf("copies of one picture = %d, want 1", copies)
	}
}
