package brandimages

import (
	"context"
	"strings"
	"testing"

	"github.com/Bengo-Hub/httpware/objectstore"
	"go.uber.org/zap"
)

// sharedTestLookup knows one featured picture by address and one pool picture by its bytes.
func sharedTestLookup(poolBytes []byte) SharedLookup {
	sum := sha256Hex(poolBytes)
	return func(_ context.Context, link, s string) (SharedFile, bool) {
		switch {
		case strings.Contains(link, "/images/public-profile/featured-products/aloe-gel.jpg"):
			return SharedFile{URL: "https://portal.example.com/images/public-profile/featured-products/aloe-gel.jpg", Source: SharedFeatured, Name: "aloe-gel.jpg", Width: 900, Height: 900}, true
		case s != "" && s == sum:
			return SharedFile{URL: "https://pub.example.com/marketflow/pool/gel.jpg", Source: SharedPool, Name: "Gel bottle"}, true
		}
		return SharedFile{}, false
	}
}

// A shared picture found on a Forever business's website is linked, never stored for the tenant:
// no object, not counted in its kept files, and deleting the entry leaves the shared file alone.
// The same bytes uploaded from a phone are linked too; anything else is stored as before.
func TestSharedPicturesAreLinkedNotCopied(t *testing.T) {
	db := openDB(t)
	tid := seedTenant(t, db)
	ctx := context.Background()
	root := t.TempDir()
	store, err := objectstore.New("marketflow", objectstore.Config{LocalRoot: root, LocalURLBase: "http://localhost/media"})
	if err != nil {
		t.Fatal(err)
	}
	poolBytes := picture(t, 21)
	s := NewService(db, store, DefaultConfig(), zap.NewNop()).WithShared(sharedTestLookup(poolBytes))

	var res ImportResult
	res.Skipped = map[string]int{}
	var known []uint64
	// (The portal's image proxy form is decoded by the real lookup, creative/shared_files.go.)
	featured := "https://portal.example.com/images/public-profile/featured-products/aloe-gel.jpg"
	if err := s.storePick(ctx, tid, Pick{URL: featured, Page: "https://portal.example.com/p/ann"}, picture(t, 22), nil, &res, &known); err != nil {
		t.Fatal(err)
	}
	if len(res.Added) != 1 {
		t.Fatalf("added %d, skipped %v", len(res.Added), res.Skipped)
	}
	// The same featured picture again (another page) is a duplicate, not a second link.
	if err := s.storePick(ctx, tid, Pick{URL: featured}, picture(t, 22), nil, &res, &known); err != nil || res.Skipped["duplicate"] != 1 {
		t.Fatalf("second import: %v %v", err, res.Skipped)
	}

	up, err := objectstore.Prepare(poolBytes, MediaType)
	if err != nil {
		t.Fatal(err)
	}
	// A phone upload of exactly the pool file's bytes: linked. (Prepare may re-encode, so the raw
	// bytes are what is matched; here the lookup is asked with the prepared bytes, as Add does.)
	s.shared = sharedTestLookup(up.Data)
	if _, err := s.Add(ctx, tid, up); err != nil {
		t.Fatalf("upload of a pool file: %v", err)
	}
	own, _ := objectstore.Prepare(picture(t, 23), MediaType)
	if _, err := s.Add(ctx, tid, own); err != nil {
		t.Fatalf("own upload: %v", err)
	}

	meta := db.Tenant.GetX(ctx, tid).Metadata
	imgs := Read(meta)
	if len(imgs) != 3 {
		t.Fatalf("entries = %d", len(imgs))
	}
	var shared, stored int
	for _, img := range imgs {
		if img.Shared != "" {
			shared++
			if !IsSharedKey(img.Key) || Owned(img.Key, tid) || img.Bytes != 0 || !Usable(img.Key, tid) {
				t.Errorf("linked entry %+v", img)
			}
		} else {
			stored++
		}
	}
	if shared != 2 || stored != 1 {
		t.Fatalf("shared %d, stored %d", shared, stored)
	}
	if files, _, _ := Usage(meta, tid, ""); files != 1 {
		t.Fatalf("kept files counted = %d, want only the own upload", files)
	}
	if got := OfKind(meta, tid, KindPhoto); len(got) != 3 {
		t.Fatalf("the ads may use all three: %d", len(got))
	}
	for _, img := range imgs {
		if img.Shared == SharedFeatured {
			if err := s.Delete(ctx, tid, img.ID); err != nil {
				t.Fatalf("delete a link: %v", err)
			}
		}
	}
	if n := len(Read(db.Tenant.GetX(ctx, tid).Metadata)); n != 2 {
		t.Fatalf("after deleting the link: %d entries", n)
	}
}

// The fixup turns a stored copy of a shared file into a link and deletes the copy; a dry run
// changes nothing, and a copy an ad still names is kept.
func TestLinkSharedCopiesFixup(t *testing.T) {
	db := openDB(t)
	tid := seedTenant(t, db)
	ctx := context.Background()
	store, err := objectstore.New("marketflow", objectstore.Config{LocalRoot: t.TempDir(), LocalURLBase: "http://localhost/media"})
	if err != nil {
		t.Fatal(err)
	}
	s := NewService(db, store, DefaultConfig(), zap.NewNop())
	// Stored before linking existed: a copy of the featured picture, recorded with its address.
	up, _ := objectstore.Prepare(picture(t, 31), MediaType)
	if _, err := s.add(ctx, tid, up, origin{Source: "https://portal.example.com/images/public-profile/featured-products/aloe-gel.jpg"}); err != nil {
		t.Fatal(err)
	}
	old := Read(db.Tenant.GetX(ctx, tid).Metadata)[0]
	s.shared = sharedTestLookup(nil)

	dry, err := s.LinkSharedCopies(ctx, false)
	if err != nil || !dry.DryRun || dry.BySource != 1 || dry.Linked != 1 {
		t.Fatalf("dry run = %+v, %v", dry, err)
	}
	if Read(db.Tenant.GetX(ctx, tid).Metadata)[0].Key != old.Key {
		t.Fatal("a dry run changed the entry")
	}
	rep, err := s.LinkSharedCopies(ctx, true)
	if err != nil || rep.Linked != 1 || rep.Deleted != 1 {
		t.Fatalf("apply = %+v, %v", rep, err)
	}
	now := Read(db.Tenant.GetX(ctx, tid).Metadata)[0]
	if now.ID != old.ID || now.Shared != SharedFeatured || !IsSharedKey(now.Key) || now.Bytes != 0 {
		t.Fatalf("entry after fixup %+v", now)
	}
	if ok, _ := store.Exists(ctx, old.Key); ok {
		t.Fatal("the copy was not deleted")
	}
	// The test database is shared with other tests, so only this tenant's entry is judged: a link
	// is never relinked or deleted again.
	if again, _ := s.LinkSharedCopies(ctx, true); again.Deleted != 0 || Read(db.Tenant.GetX(ctx, tid).Metadata)[0].Key != now.Key {
		t.Fatalf("a link changed again: %+v", again)
	}
}
