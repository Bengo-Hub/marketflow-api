package adsetup

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/auditlog"
	"github.com/bengobox/marketflow-api/internal/integrations/google"
)

func sha(s string) string {
	b := sha256.Sum256([]byte(s))
	return hex.EncodeToString(b[:])
}

// dmRec is a Data Manager fake: it records each request and answers with status (200 by default).
type dmRec struct {
	mu     sync.Mutex
	paths  []string
	bodies []map[string]any
	status int
}

func (d *dmRec) server(t *testing.T) string {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var m map[string]any
		_ = json.Unmarshal(b, &m)
		d.mu.Lock()
		d.paths, d.bodies = append(d.paths, r.Method+" "+r.URL.Path), append(d.bodies, m)
		st := d.status
		d.mu.Unlock()
		if st >= 300 {
			w.WriteHeader(st)
			_, _ = io.WriteString(w, `{"error":{"status":"UNAVAILABLE","message":"busy"}}`)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/userLists") {
			_, _ = io.WriteString(w, `{"id":"555","displayName":"x"}`)
			return
		}
		_, _ = io.WriteString(w, `{"requestId":"r1"}`)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func (d *dmRec) count(prefix string) int {
	n := 0
	for _, p := range d.paths {
		if strings.HasPrefix(p, prefix) {
			n++
		}
	}
	return n
}

func TestCustomerMatchConsentOnlyHashedRefreshAndGiveUp(t *testing.T) {
	db := autoDB(t)
	ctx := context.Background()
	tn, a := recTenant(t, db, ctx, map[string]any{})
	src := map[string]any{"consent_source": "website newsletter"}
	jane := db.Contact.Create().SetTenantID(tn.ID).SetEmail(" Jane.Doe+news@Gmail.com").SetPhone("0712 345 678").
		SetSubscribedEmail(true).SetMetadata(src).SaveX(ctx) // email opt-in only: the phone stays out
	legacy := db.Contact.Create().SetTenantID(tn.ID).SetEmail("legacy@example.com").SetSubscribedEmail(true).SetSubscribedSms(true).
		SetMetadata(map[string]any{}).SaveX(ctx) // no recorded source: never sent
	left := db.Contact.Create().SetTenantID(tn.ID).SetEmail("left@example.com").SetSubscribedEmail(false).
		SetMetadata(map[string]any{"consent_source": "website", "opted_out": map[string]any{"email": "2026-11-30T00:00:00Z"},
			contactCMKey: "2026-11-20T00:00:00Z"}).SaveX(ctx) // sent before, opted out since

	f := &fake{reads: map[string]string{
		"asset_group":        `{"results":[{"assetGroup":{"id":"44","name":"Main","adStrength":"GOOD"},"campaign":{"id":"7","name":"Software"}}]}`,
		"asset_group_asset":  `{}`,
		"user_list":          `{"results":[{"userList":{"id":"555"}}]}`,
		"asset_group_signal": `{"results":[{"assetGroup":{"id":"44"},"assetGroupSignal":{"resourceName":"customers/1/assetGroupSignals/44~9","audience":{"audience":"customers/1/audiences/9"}}}]}`,
		"audience": `{"results":[{"audience":{"resourceName":"customers/1/audiences/9","scope":"ASSET_GROUP","dimensions":[{"audienceSegments":{"segments":[` +
			`{"customAudience":{"customAudience":"customers/1/customAudiences/3"}}]}}]}}]}`,
	}, write: `{"results":[{"resourceName":"x"}]}`}
	srv := f.server(t)
	ads := google.Ads{HTTP: srv.Client(), Base: srv.URL, Version: "v26", AccessToken: "tok"}
	dm := &dmRec{}
	slept := 0
	o := recOptimiser(db)
	o.H.DMBase = dm.server(t)
	o.H.dmToken = func(context.Context, *ent.ConnectedAccount) (string, error) { return "tok", nil }
	o.H.dmSleep = func(context.Context, time.Duration) { slept++ }
	now := time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)
	o.Now = func() time.Time { return now }

	// 1. The first run only offers the card; nothing reaches Google.
	if err := o.customerMatch(ctx, ads, a, tn); err != nil {
		t.Fatal(err)
	}
	rows := db.AuditLog.Query().Where(auditlog.TenantIDEQ(tn.ID)).AllX(ctx)
	var card Change
	for _, r := range rows {
		if c := changeOf(r); c.Kind == KindCustomerMatch {
			card = c
		}
	}
	if card.Status != ChangePending || !strings.Contains(card.Title, "1 consented contacts") || len(dm.paths) != 0 {
		t.Fatalf("card %+v, requests %v", card, dm.paths)
	}

	// 2. Approve: the list, the upload (hashed, consented only), the removal and the signal.
	a = db.ConnectedAccount.GetX(ctx, a.ID)
	c, err := o.CustomerMatchAct(ctx, ads, a, card, "approve", "owner@example.com")
	if err != nil || c.Status != ChangeApplied || c.Undo["list_id"] != "555" {
		t.Fatalf("approve %v %+v", err, c)
	}
	if dm.count("POST /accountTypes/GOOGLE_ADS/accounts/1/userLists") != 1 || dm.count("POST /audienceMembers:ingest") != 1 || dm.count("POST /audienceMembers:remove") != 1 {
		t.Fatalf("requests %v", dm.paths)
	}
	var ingest, remove map[string]any
	for i, p := range dm.paths {
		switch p {
		case "POST /audienceMembers:ingest":
			ingest = dm.bodies[i]
		case "POST /audienceMembers:remove":
			remove = dm.bodies[i]
		}
	}
	members := ingest["audienceMembers"].([]any)
	ids := members[0].(map[string]any)["userData"].(map[string]any)["userIdentifiers"].([]any)
	if len(members) != 1 || len(ids) != 1 || ids[0].(map[string]any)["emailAddress"] != sha("janedoe@gmail.com") ||
		ingest["encoding"] != "HEX" || ingest["termsOfService"].(map[string]any)["customerMatchTermsOfServiceStatus"] != "ACCEPTED" {
		t.Fatalf("ingest %v", ingest)
	}
	body, _ := json.Marshal(ingest)
	if strings.Contains(string(body), "legacy") || strings.Contains(strings.ToLower(string(body)), "gmail.com") || strings.Contains(string(body), sha("+254712345678")) {
		t.Fatalf("sent what it must not: %s", body)
	}
	rids := remove["audienceMembers"].([]any)[0].(map[string]any)["userData"].(map[string]any)["userIdentifiers"].([]any)
	if rids[0].(map[string]any)["emailAddress"] != sha("left@example.com") {
		t.Fatalf("remove %v", remove)
	}
	if _, ok := db.Contact.GetX(ctx, jane.ID).Metadata[contactCMKey]; !ok {
		t.Fatal("jane not marked as sent")
	}
	if _, ok := db.Contact.GetX(ctx, left.ID).Metadata[contactCMKey]; ok {
		t.Fatal("the opt-out is still marked as sent")
	}
	if _, ok := db.Contact.GetX(ctx, legacy.ID).Metadata[contactCMKey]; ok {
		t.Fatal("legacy was sent")
	}
	all := strings.Join(f.writes, "\n")
	if !strings.Contains(all, "/customers/1/audiences:mutate") || !strings.Contains(all, `"userList":{"userList":"customers/1/userLists/555"}`) ||
		!strings.Contains(all, `"customAudience":"customers/1/customAudiences/3"`) {
		t.Fatalf("signal %s", all)
	}

	// 3. Not due again for a week; another replica holding the hour's claim also stops it.
	a = db.ConnectedAccount.GetX(ctx, a.ID)
	n := len(dm.paths)
	now = now.Add(3 * 24 * time.Hour)
	_ = o.customerMatch(ctx, ads, a, tn)
	now = now.Add(5 * 24 * time.Hour)
	o.Claim = func(context.Context, string, time.Duration) bool { return false }
	_ = o.customerMatch(ctx, ads, a, tn)
	if len(dm.paths) != n {
		t.Fatalf("refreshed early or without the claim: %v", dm.paths[n:])
	}

	// 4. Google keeps failing: 3 tries per call, waits 1, 2, 4, 8 days, then gives up with a card.
	o.Claim = func(context.Context, string, time.Duration) bool { return true }
	dm.status = http.StatusServiceUnavailable
	var waits []time.Duration
	for i := 0; i < 5; i++ {
		a = db.ConnectedAccount.GetX(ctx, a.ID)
		_ = o.customerMatch(ctx, ads, a, tn)
		a = db.ConnectedAccount.GetX(ctx, a.ID)
		s := cmStateOf(a)
		if s.Failures != i+1 {
			t.Fatalf("try %d: %+v", i, s)
		}
		if i < 4 {
			next, _ := time.Parse(time.RFC3339, s.NextAt)
			waits = append(waits, next.Sub(now))
			now = next
		} else if s.Status != "failed" || s.NextAt != "" {
			t.Fatalf("did not give up: %+v", s)
		}
	}
	for i, w := range waits {
		base := 24 * time.Hour << i
		if w < base || w > base+base/10 {
			t.Fatalf("wait %d: %v", i, waits)
		}
	}
	if slept < 10 {
		t.Fatalf("calls were not retried: %d sleeps", slept)
	}
	stopped := len(dm.paths)
	now = now.Add(30 * 24 * time.Hour)
	_ = o.customerMatch(ctx, ads, a, tn)
	if len(dm.paths) != stopped {
		t.Fatal("tried again after giving up")
	}
	var failed Change
	for _, r := range db.AuditLog.Query().Where(auditlog.TenantIDEQ(tn.ID)).AllX(ctx) {
		if c := changeOf(r); c.Key == KindCustomerMatch+":refresh:"+a.ID.String() {
			failed = c
		}
	}
	if failed.Status != ChangeFailed || !strings.Contains(failed.Error, "5 times") {
		t.Fatalf("give-up card %+v", failed)
	}

	// 5. Try again once Google answers: the count starts over and the card is resolved.
	dm.status = 0
	if err := o.RetryCustomerMatch(ctx, a); err != nil {
		t.Fatal(err)
	}
	if s := cmStateOf(db.ConnectedAccount.GetX(ctx, a.ID)); s.Status != "active" || s.Failures != 0 {
		t.Fatalf("after retry %+v", s)
	}
}
