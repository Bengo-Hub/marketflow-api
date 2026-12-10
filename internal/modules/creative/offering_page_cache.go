package creative

import (
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

// offeringPageTTL keeps a looked-up page for a while, so the Posts list (up to 50 previews, many
// of one brief) and repeated dashboard loads ask the catalogue once per tenant and title.
// "No clear match" is an answer and is kept too; a failed search is never kept.
const (
	offeringPageTTL = 10 * time.Minute
	offeringPageMax = 2000
)

type offeringPageEntry struct {
	page string
	exp  time.Time
}

var offeringPages = struct {
	sync.Mutex
	m map[string]offeringPageEntry
}{m: map[string]offeringPageEntry{}}

func offeringPageKey(tenantID uuid.UUID, title string) string {
	return tenantID.String() + "|" + strings.ToLower(strings.TrimSpace(title))
}

func cachedOfferingPage(key string, now time.Time) (string, bool) {
	offeringPages.Lock()
	defer offeringPages.Unlock()
	e, ok := offeringPages.m[key]
	if !ok || now.After(e.exp) {
		return "", false
	}
	return e.page, true
}

func storeOfferingPage(key, page string, now time.Time) {
	offeringPages.Lock()
	defer offeringPages.Unlock()
	if len(offeringPages.m) >= offeringPageMax {
		// Drop the expired entries first; if every entry is still fresh, start over.
		for k, e := range offeringPages.m {
			if now.After(e.exp) {
				delete(offeringPages.m, k)
			}
		}
		if len(offeringPages.m) >= offeringPageMax {
			offeringPages.m = map[string]offeringPageEntry{}
		}
	}
	offeringPages.m[key] = offeringPageEntry{page: page, exp: now.Add(offeringPageTTL)}
}
