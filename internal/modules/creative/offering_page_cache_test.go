package creative

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/google/uuid"
)

// One catalogue search per tenant and title: the Posts list previews many posts of one brief.
// A failed search is not kept, so the next caption asks again.
func TestOfferingPageAsksTheCatalogueOncePerTitle(t *testing.T) {
	calls := 0
	fail := true
	k := &PostKit{Search: func(context.Context, uuid.UUID, string, int) ([]Offering, error) {
		calls++
		if fail {
			return nil, errors.New("inventory down")
		}
		return []Offering{{Name: "Kids coding course", URL: "https://example.com/kids"}}, nil
	}}
	b := &ent.CreativeBrief{TenantID: uuid.New(), Title: "Kids coding course for teens"}

	if got := k.OfferingPage(context.Background(), b); got != "" || calls != 1 {
		t.Fatalf("failed search: page %q, calls %d", got, calls)
	}
	fail = false
	for i := 0; i < 3; i++ {
		if got := k.OfferingPage(context.Background(), b); got != "https://example.com/kids" {
			t.Fatalf("page %q", got)
		}
	}
	if calls != 2 {
		t.Fatalf("the failure was kept or the hit was not: %d calls", calls)
	}
	other := &ent.CreativeBrief{TenantID: uuid.New(), Title: b.Title}
	k.OfferingPage(context.Background(), other)
	if calls != 3 {
		t.Fatalf("another tenant shares the entry: %d calls", calls)
	}
}

func TestOfferingPageCacheExpiresAndStaysBounded(t *testing.T) {
	now := time.Now()
	key := offeringPageKey(uuid.New(), "Shea butter")
	storeOfferingPage(key, "", now)
	if page, ok := cachedOfferingPage(key, now.Add(time.Minute)); !ok || page != "" {
		t.Fatal("no match is an answer and is kept")
	}
	if _, ok := cachedOfferingPage(key, now.Add(offeringPageTTL+time.Second)); ok {
		t.Fatal("an expired entry is used")
	}
	for i := 0; i < offeringPageMax+5; i++ {
		storeOfferingPage(offeringPageKey(uuid.New(), "x"), "p", now)
	}
	offeringPages.Lock()
	n := len(offeringPages.m)
	offeringPages.Unlock()
	if n > offeringPageMax {
		t.Fatalf("cache grew to %d", n)
	}
}
