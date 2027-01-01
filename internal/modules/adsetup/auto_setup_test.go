package adsetup

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	entsql "entgo.io/ent/dialect/sql"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/encryption"
	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/auditlog"
	"github.com/bengobox/marketflow-api/internal/ent/campaign"
	"github.com/bengobox/marketflow-api/internal/ent/connectedaccount"
	"github.com/bengobox/marketflow-api/internal/ent/providersetting"
	"github.com/bengobox/marketflow-api/internal/integrations/meta"
	"github.com/bengobox/marketflow-api/internal/modules/adsmanager"
	"github.com/bengobox/marketflow-api/internal/modules/googleads"
	"github.com/bengobox/marketflow-api/internal/platform/metalock"
)

const (
	pixelsRead = "/v27.0/act_77/adspixels"
	formsRead  = "/v27.0/p1/leadgen_forms"
	lockedBody = `{"error":{"message":"This request requires the user to take a pending action","code":31,"error_subcode":3858385}}`
)

// setupFixture is a newly connected Meta ad account with one Page. What the fake Meta makes, it shows
// at the next read.
func setupFixture(t *testing.T) (*Handler, *fake, *ent.ConnectedAccount) {
	t.Helper()
	db := autoDB(t)
	ctx := context.Background()
	key, err := encryption.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	keys := encryption.NewKeyProvider(nil, key)
	a := metaAccount(t, db, ctx, keys)
	a = db.ConnectedAccount.UpdateOne(a).SetExternalID("act_77").SaveX(ctx)
	tok, err := keys.Encrypt(ctx, "ptok")
	if err != nil {
		t.Fatal(err)
	}
	db.ConnectedAccount.Create().SetTenantID(a.TenantID).SetAccountType(typePage).SetPlatform("facebook").SetExternalID("p1").
		SetStatus("active").SetDisplayName("Shop").SetTokenCiphertext(tok).ExecX(ctx)
	t.Cleanup(func() {
		_, _ = db.ProviderSetting.Delete().Where(providersetting.TenantIDEQ(a.TenantID.String())).Exec(ctx)
		_, _ = db.ServiceConfig.Delete().Where(func(s *entsql.Selector) { s.Where(entsql.EQ("tenant_id", a.TenantID)) }).Exec(ctx)
		_, _ = db.Campaign.Delete().Where(campaign.TenantIDEQ(a.TenantID)).Exec(ctx)
	})
	f := &fake{reads: metaReads(), write: `{"id":"55"}`}
	f.reads["/v27.0/dataset_quality"] = `{"web":[]}`
	f.wrote = func(path string) {
		switch path {
		case pixelsRead:
			f.reads[path] = `{"data":[{"id":"55","name":"Meta Test pixel"}]}`
		case formsRead:
			f.reads[path] = `{"data":[{"id":"2","name":"Meta Test leads","status":"ACTIVE"}]}`
		}
	}
	srv := f.server(t)
	return &Handler{DB: db, Keys: keys, Logger: zap.NewNop(), Meta: meta.NewClient("").WithBase(srv.URL, srv.Client()),
		CanManage: func(context.Context, uuid.UUID) bool { return true }}, f, a
}

func fresh(t *testing.T, h *Handler, a *ent.ConnectedAccount) *ent.ConnectedAccount {
	t.Helper()
	return h.DB.ConnectedAccount.GetX(context.Background(), a.ID)
}

// page is what the set-up page gets for the account.
func page(t *testing.T, h *Handler, a *ent.ConnectedAccount, method, query, body string) Checklist {
	t.Helper()
	r := httptest.NewRequest(method, "/x"+query, strings.NewReader(body))
	r.Header.Set("X-Tenant-ID", a.TenantID.String())
	rc := chi.NewRouteContext()
	rc.URLParams.Add("id", a.ID.String())
	r = r.WithContext(context.WithValue(r.Context(), chi.RouteCtxKey, rc))
	w := httptest.NewRecorder()
	if method == http.MethodPost {
		h.Confirm(w, r)
	} else {
		h.Get(w, r)
	}
	var out Checklist
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || w.Code != http.StatusOK {
		t.Fatalf("%s %s: %d %s", method, query, w.Code, w.Body)
	}
	return out
}

func TestNewMetaAccountIsSetUpByItself(t *testing.T) {
	h, f, a := setupFixture(t)
	ctx := context.Background()

	// Opening the page writes nothing at Meta and says that the work is coming.
	list := page(t, h, a, http.MethodGet, "", "")
	if n := find(t, list.Items, "meta.pixel").Auto; len(f.writes) != 0 || !list.AutoFix || !list.Applying || n == nil || n.State != AutoApplying {
		t.Fatalf("before the first look: %+v, writes %v", list, f.writes)
	}

	h.setupOne(ctx, a)
	if len(f.writes) != 2 || !strings.HasPrefix(f.writes[0], pixelsRead+" ") || !strings.Contains(f.writes[0], "name=Meta+Test+pixel") ||
		!strings.HasPrefix(f.writes[1], formsRead+" ") || !strings.Contains(f.writes[1], "access_token=ptok") {
		t.Fatalf("writes %v", f.writes)
	}
	set := map[string]string{}
	for _, r := range h.DB.ProviderSetting.Query().Where(providersetting.TenantIDEQ(a.TenantID.String()), providersetting.ProviderNameEQ(capiName)).AllX(ctx) {
		set[r.Key] = r.Value
	}
	if set[capiPixel] != "55" || set[CAPIAccountKey] != "act_77" {
		t.Errorf("the pixel must open the next fix, sending to it: %v", set)
	}
	logged := h.DB.AuditLog.Query().Where(auditlog.TenantIDEQ(a.TenantID), auditlog.EventEQ("ads_setup.fix")).AllX(ctx)
	if len(logged) != 3 {
		t.Errorf("activity log: %d entries", len(logged))
	}
	for _, l := range logged {
		if l.Payload["automatic"] != true || l.Payload["ok"] != true {
			t.Errorf("log entry %v", l.Payload)
		}
	}
	a = fresh(t, h, a)
	if at := stampOf(a, setupNext); time.Until(at) <= 0 || time.Until(at) > setupSoon {
		t.Errorf("after a change the next look is soon: %v", at)
	}

	// A second look finds nothing to do and leaves the account alone for the usual interval.
	made, wait, err := h.ApplySetup(ctx, a.ID)
	if err != nil || made != 0 || wait != 24*time.Hour || len(f.writes) != 2 {
		t.Fatalf("second look: made %d, wait %v, err %v, writes %v", made, wait, err, f.writes)
	}
	list = page(t, h, fresh(t, h, a), http.MethodGet, "?refresh=1", "")
	for _, k := range []string{"meta.pixel", "meta.conversions_api", "meta.lead_form:p1"} {
		it := find(t, list.Items, k)
		if it.Status != StatusOK || it.Auto == nil || it.Auto.State != AutoDone {
			t.Errorf("%s: %s %+v", k, it.Status, it.Auto)
		}
	}
	if list.Applying {
		t.Error("nothing is open any more")
	}

	// The owner archives the form on Facebook: it is not made again.
	f.reads[formsRead] = `{"data":[{"id":"2","name":"Meta Test leads","status":"ARCHIVED"}]}`
	if made, _, err := h.ApplySetup(ctx, a.ID); err != nil || made != 0 || len(f.writes) != 2 {
		t.Fatalf("a form taken out came back: %d %v %v", made, err, f.writes)
	}
	a = fresh(t, h, a)
	it := find(t, h.cache[a.ID].list.Items, "meta.lead_form:p1")
	if n := h.noteOf(it, setupOf(a), a, defaults(), "shop", time.Now().Add(time.Hour), time.Time{}); n == nil || n.State != AutoManual || !strings.Contains(n.Text, "taken out") {
		t.Errorf("note %+v", n)
	}
}

// The sending of leads to Meta stays a button for a pharmacy, whose leads tell of people's health, and
// wherever it is switched off. The pixel and the form are made all the same.
func TestLeadsThatStayAButton(t *testing.T) {
	for name, c := range map[string]struct {
		set func(h *Handler, a *ent.ConnectedAccount)
		why bool
	}{
		"pharmacy": {func(h *Handler, a *ent.ConnectedAccount) {
			h.DB.Tenant.UpdateOneID(a.TenantID).SetBusinessType("pharmacy").ExecX(context.Background())
		}, true},
		"switched off": {func(h *Handler, a *ent.ConnectedAccount) {
			h.DB.ServiceConfig.Create().SetTenantID(a.TenantID).SetConfigKey(KeyAutoLeads).SetConfigValue("off").ExecX(context.Background())
		}, false},
	} {
		t.Run(name, func(t *testing.T) {
			h, f, a := setupFixture(t)
			ctx := context.Background()
			c.set(h, a)
			h.setupOne(ctx, a)
			if len(f.writes) != 2 {
				t.Fatalf("the pixel and the form are still made: %v", f.writes)
			}
			if n := h.DB.ProviderSetting.Query().Where(providersetting.TenantIDEQ(a.TenantID.String()), providersetting.ProviderNameEQ(capiName)).CountX(ctx); n != 0 {
				t.Error("leads must not go to Meta by themselves")
			}
			list := page(t, h, fresh(t, h, a), http.MethodGet, "?refresh=1", "")
			it := find(t, list.Items, "meta.conversions_api")
			if it.Fix == nil || it.Fix.Auto || it.Auto != nil || list.Applying || strings.Contains(it.Detail, "health") != c.why {
				t.Errorf("a button for the owner: %+v, applying %v", it, list.Applying)
			}
		})
	}
}

func TestWhoseLeadsGoByThemselves(t *testing.T) {
	for _, c := range []struct {
		on, notFor, business string
		want                 bool
	}{
		{"", "", "retail", true}, {"", "", " Pharmacy ", false}, {"off", "", "retail", false},
		{"on", "none", "pharmacy", true}, {"on", "salon, Services", "services", false}, {"on", "salon", "pharmacy", true},
	} {
		cfg := parseConfig(func(k string) string { return map[string]string{KeyAutoLeads: c.on, KeyAutoLeadsNotFor: c.notFor}[k] })
		if got := cfg.sendsLeads(c.business); got != c.want {
			t.Errorf("%+v: %v", c, got)
		}
	}
}

func TestAutomaticSetupCanBeSwitchedOff(t *testing.T) {
	h, f, a := setupFixture(t)
	ctx := context.Background()
	h.DB.ServiceConfig.Create().SetTenantID(a.TenantID).SetConfigKey(KeyAutoFix).SetConfigValue("off").ExecX(ctx)
	h.setupOne(ctx, a)
	list := page(t, h, fresh(t, h, a), http.MethodGet, "", "")
	if len(f.writes) != 0 || list.AutoFix || list.Applying || find(t, list.Items, "meta.pixel").Auto != nil || find(t, list.Items, "meta.pixel").Fix == nil {
		t.Fatalf("switched off: %+v, writes %v", list, f.writes)
	}
}

// While somebody else holds the account nothing is made and its turn stays.
func TestSetupWaitsForWhoeverHoldsTheAccount(t *testing.T) {
	h, f, a := setupFixture(t)
	ctx := context.Background()
	h.Lock = func(context.Context, string, time.Duration) (func(), bool, error) { return nil, false, nil }
	h.setupOne(ctx, a)
	h.Lock = func(context.Context, string, time.Duration) (func(), bool, error) {
		return nil, false, errors.New("redis is down")
	}
	h.setupOne(ctx, a)
	turn := func() bool {
		return h.setupTurn(time.Now()).Where(connectedaccount.IDEQ(a.ID)).ExistX(ctx)
	}
	if len(f.writes) != 0 || !turn() {
		t.Fatalf("writes %v, still its turn: %v", f.writes, turn())
	}
	released := 0
	h.Lock = func(context.Context, string, time.Duration) (func(), bool, error) {
		return func() { released++ }, true, nil
	}
	h.setupOne(ctx, a)
	if len(f.writes) != 2 || released != 1 || turn() {
		t.Fatalf("writes %v, released %d, still its turn: %v", f.writes, released, turn())
	}
	// Switching the automatic set-up on brings the account's turn forward.
	if err := h.setupNow(ctx, a.TenantID); err != nil || !turn() {
		t.Fatalf("its turn was not brought forward: %v", err)
	}
}

// Two ad accounts of one business: only the one its ads run on gets a pixel and the events.
func TestOnlyTheAccountAdsRunOnIsFed(t *testing.T) {
	h, f, a := setupFixture(t)
	ctx := context.Background()
	h.DB.ConnectedAccount.UpdateOne(a).SetDisplayName("Z second").ExecX(ctx)
	h.DB.ConnectedAccount.Create().SetTenantID(a.TenantID).SetAccountType(typeMeta).SetPlatform("meta").SetExternalID("act_88").
		SetStatus("active").SetDisplayName("A main").ExecX(ctx)
	h.setupOne(ctx, a)
	if len(f.writes) != 1 || !strings.HasPrefix(f.writes[0], formsRead) {
		t.Fatalf("the second account got more than the Page's form: %v", f.writes)
	}
	list := page(t, h, fresh(t, h, a), http.MethodGet, "", "")
	if it := find(t, list.Items, "meta.pixel"); it.Status != StatusInfo || !strings.Contains(it.Detail, "A main") || it.Fix == nil || it.Fix.Auto {
		t.Errorf("pixel of the second account: %+v", it)
	}
}

func TestARefusedFixWaitsLongerEachTimeAndIsThenLeftToTheOwner(t *testing.T) {
	h, f, a := setupFixture(t)
	ctx := context.Background()
	f.fail = map[string]string{"leadgen_forms": `{"error":{"message":"Page is restricted","code":200}}`}
	if made, wait, err := h.ApplySetup(ctx, a.ID); err != nil || made != 2 || wait != setupSoon {
		t.Fatalf("made %d, wait %v, err %v", made, wait, err)
	}
	if made, wait, err := h.ApplySetup(ctx, a.ID); err != nil || made != 0 || wait < 23*time.Hour || len(f.writes) != 2 {
		t.Fatalf("tried again at once: made %d, wait %v, err %v, writes %v", made, wait, err, f.writes)
	}
	list := page(t, h, fresh(t, h, a), http.MethodGet, "", "")
	n := find(t, list.Items, "meta.lead_form:p1").Auto
	if n == nil || n.State != AutoRetry || !strings.Contains(n.Text, "Page is restricted") || n.Next == "" || list.Applying {
		t.Fatalf("note %+v", n)
	}

	st, refused := setupState{Items: map[string]setupMark{}}, &meta.GraphError{Status: 400, Code: 200, Message: "no"}
	it := Item{Key: "meta.lead_form:p1", Fix: &Fix{Auto: true, Token: "t", run: func(context.Context, map[string]string) error { return nil }}}
	now := time.Now()
	for try, days := range []int{1, 2, 4, 7, 7} {
		if !st.due(it, now, time.Time{}) {
			t.Fatalf("try %d is not due", try+1)
		}
		st.mark(it, now, false, refused)
		if got := st.Items[it.Key].Next.Sub(now.UTC()); got != time.Duration(days)*24*time.Hour {
			t.Errorf("after try %d it waits %v", try+1, got)
		}
		if st.due(it, now.Add(time.Hour), time.Time{}) {
			t.Errorf("due again an hour after try %d", try+1)
		}
		now = st.Items[it.Key].Next
	}
	if st.due(it, now.Add(90*24*time.Hour), time.Time{}) {
		t.Error("a sixth try")
	}
	if n := h.noteOf(it, st, a, defaults(), "shop", now, time.Time{}); n == nil || n.State != AutoManual || !strings.Contains(n.Text, "5 times") {
		t.Errorf("note %+v", n)
	}
	// A new sign-in and another proposal start afresh; a server fault is tried again within the hour.
	if !st.due(it, now, now.Add(time.Minute)) {
		t.Error("a new sign-in must start again")
	}
	other := it
	other.Fix = &Fix{Auto: true, Token: "u", run: it.Fix.run}
	if !st.due(other, now, time.Time{}) {
		t.Error("another proposal must start again")
	}
	st.mark(other, now, false, &meta.GraphError{Status: 503})
	if got := st.Items[it.Key]; got.Tries != 1 || got.Next.Sub(now.UTC()) != 30*time.Minute {
		t.Errorf("a server fault: %+v", got)
	}
}

// What only the owner knows is asked for, and the page of a refused fix shows how to do it by hand.
func TestSetupAsksForWhatOnlyTheOwnerHas(t *testing.T) {
	h := &Handler{Logger: zap.NewNop()}
	a := &ent.ConnectedAccount{AccountType: typeGoogle, ExternalID: "1"}
	run := func(context.Context, map[string]string) error { return nil }
	call := Item{Key: "google.call", Status: StatusWarning, Fix: &Fix{Auto: true, Token: "t", run: run, Fields: []Field{{Key: "phone", Label: "Phone number", Required: true}}}}
	list, open := h.shown(Checklist{Items: []Item{call}}, a, defaults(), "shop")
	if n := list.Items[0].Auto; open || n == nil || n.State != AutoNeeds || !strings.Contains(n.Text, "phone number") || n.Link == nil || n.Link.URL != "/shop/settings/profile" {
		t.Fatalf("note %+v, open %v", list.Items[0].Auto, open)
	}
	for key := range handSteps {
		it := Item{Key: key, Fix: &Fix{Auto: true, Token: "t", run: run}}
		a.Metadata = map[string]any{metaSetup: map[string]any{"items": map[string]any{key: map[string]any{
			"token": "t", "at": "2026-12-01T00:00:00Z", "tries": 5, "error": "no"}}}}
		list, _ := h.shown(Checklist{Items: []Item{it}}, a, defaults(), "shop")
		if got := list.Items[0]; got.Auto == nil || got.Auto.State != AutoManual || len(got.Steps) == 0 || got.Link == nil || !httpsURL(got.Link.URL) {
			t.Errorf("%s: %+v", key, got)
		}
	}
}

// Facebook's lock stops the change to the ad account only. The Page's form is made, and the pixel
// follows once Facebook passes the test ad.
func TestFacebooksLockAndTheTestAd(t *testing.T) {
	h, f, a := setupFixture(t)
	ctx := context.Background()
	f.fail = map[string]string{"adspixels": lockedBody}
	if made, _, err := h.ApplySetup(ctx, a.ID); err != nil || made != 1 {
		t.Fatalf("made %d, err %v, writes %v", made, err, f.writes)
	}
	a = fresh(t, h, a)
	list := page(t, h, a, http.MethodGet, "?refresh=1", "")
	lock, pixel := find(t, list.Items, "meta.lock"), find(t, list.Items, "meta.pixel")
	if lock.Status != StatusAction || len(lock.Steps) < 3 || lock.Link == nil || pixel.Auto == nil || pixel.Auto.State != AutoNeeds || list.Applying {
		t.Fatalf("lock %+v, pixel %+v", lock, pixel.Auto)
	}
	if len(f.writes) != 2 {
		t.Fatalf("a test ad needs the parts of an earlier boost: %v", f.writes)
	}

	shop := h.DB.ConnectedAccount.Query().Where(connectedaccount.TenantIDEQ(a.TenantID), connectedaccount.ExternalIDEQ("p1")).OnlyX(ctx)
	h.DB.Campaign.Create().SetTenantID(a.TenantID).SetName("Boost").SetPlatform("meta").SetStatus("failed").SetMetadata(map[string]any{"launch": map[string]any{
		"plan":  map[string]any{"ad_account_connected_id": a.ID.String(), "page_connected_id": shop.ID.String(), "objective": "OUTCOME_SALES"},
		"state": map[string]any{"stage": "failed", "meta_adset_id": "as1", "meta_creative_id": "cr1"},
	}}).ExecX(ctx)
	hourAgo := time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)
	locked := func() {
		t.Helper()
		if err := googleads.PatchMetadata(ctx, h.DB, a.ID, map[string]any{"facebook_lock_at": hourAgo, metaLockTry: hourAgo}); err != nil {
			t.Fatal(err)
		}
	}

	// Still locked: the test is refused, and pressing Check again right after does not send another.
	locked()
	f.fail["act_77/ads"] = lockedBody
	for range 2 {
		if it := find(t, page(t, h, a, http.MethodGet, "?refresh=1", "").Items, "meta.lock"); it.Status != StatusAction {
			t.Fatalf("still locked: %+v", it)
		}
	}
	if len(f.writes) != 3 || !strings.HasPrefix(f.writes[2], "/v27.0/act_77/ads ") || !strings.Contains(f.writes[2], "validate_only") || !strings.Contains(f.writes[2], "status=PAUSED") {
		t.Fatalf("test ad: %v", f.writes)
	}

	// Somebody who may not manage the account sends no test.
	locked()
	h.CanManage = func(context.Context, uuid.UUID) bool { return false }
	page(t, h, a, http.MethodGet, "?refresh=1", "")
	h.CanManage = func(context.Context, uuid.UUID) bool { return true }
	if len(f.writes) != 3 {
		t.Fatalf("a test for somebody who may not change the account: %v", f.writes)
	}

	// Passed: the point turns, and the pixel is made at the next look.
	f.fail, f.write = nil, `{"success":true}`
	list = page(t, h, a, http.MethodGet, "?refresh=1", "")
	if it := find(t, list.Items, "meta.lock"); it.Status != StatusInfo || !strings.Contains(it.Detail, "Try again") || !list.Applying {
		t.Fatalf("passed: %+v, applying %v", it, list.Applying)
	}
	if it := find(t, list.Items, "meta.whatsapp:p1"); it.Status != StatusOK || !strings.Contains(it.Detail, "Meta took an ad") {
		t.Errorf("an ad set that opens WhatsApp proves the number: %+v", it)
	}
	if !h.setupTurn(time.Now()).Where(connectedaccount.IDEQ(a.ID)).ExistX(ctx) {
		t.Error("the open fix must bring the account's turn forward")
	}
	f.write = `{"id":"55"}`
	if made, _, err := h.ApplySetup(ctx, a.ID); err != nil || made != 2 {
		t.Fatalf("after the lock: made %d, err %v, writes %v", made, err, f.writes)
	}
}

// MarketFlow asks by itself once a day whether Facebook's lock is over, for a week after the last
// refusal at most, and tells the owner once. It starts no ad.
func TestTheDailyLookAtFacebooksLock(t *testing.T) {
	h, f, a := setupFixture(t)
	ctx := context.Background()
	h.DB.Campaign.Create().SetTenantID(a.TenantID).SetName("Boost").SetPlatform("meta").SetStatus("failed").SetMetadata(map[string]any{"launch": map[string]any{
		"plan":  map[string]any{"ad_account_connected_id": a.ID.String(), "objective": "OUTCOME_SALES"},
		"state": map[string]any{"stage": "failed", "failed_at": "ad", "meta_adset_id": "as1", "meta_creative_id": "cr1", "error": "meta ad: 200 (code 31): pending"},
	}}).ExecX(ctx)
	var told []adsmanager.FailedLaunch
	h.OnLifted = func(_ context.Context, l adsmanager.FailedLaunch) { told = append(told, l) }
	ago := func(d time.Duration) string { return time.Now().Add(-d).UTC().Format(time.RFC3339) }
	look := func(what string, lock, try, tested time.Duration, open bool, tests int) {
		t.Helper()
		stamps := map[string]any{"facebook_lock_at": ago(lock), metaLockTry: nil, metaLockTested: nil}
		if try > 0 {
			stamps[metaLockTry] = ago(try)
		}
		if tested > 0 {
			stamps[metaLockTested] = ago(tested)
		}
		if err := googleads.PatchMetadata(ctx, h.DB, a.ID, stamps); err != nil {
			t.Fatal(err)
		}
		before := len(f.writes)
		if got := h.lookAtLock(ctx, fresh(t, h, a), 7); got != open || len(f.writes)-before != tests {
			t.Errorf("%s: come back %v, %d tests", what, got, len(f.writes)-before)
		}
	}
	const day = 24 * time.Hour

	f.fail = map[string]string{"act_77/ads": lockedBody}
	look("refused an hour ago", time.Hour, 0, 0, true, 0)
	look("asked an hour ago", 2*day, time.Hour, 0, true, 0)
	look("still locked", 2*day, day, 0, true, 1)
	if at, _ := metalock.Since(fresh(t, h, a), time.Now()); time.Since(at) < 47*time.Hour {
		t.Errorf("the look renewed the lock, and would go on for ever: %v", at)
	}
	look("a week ago", 8*day, 0, 0, false, 0)
	look("a test that did not see the lock", day, 0, 3*day, false, 0)
	if len(told) != 0 {
		t.Fatalf("told too early: %+v", told)
	}

	f.fail, f.write = nil, `{"success":true}`
	look("over", 2*day, day, 0, false, 1)
	if len(told) != 1 || told[0].Remedy == nil || told[0].Remedy.Code != adsmanager.RemedyLifted || time.Since(told[0].At) < 47*time.Hour {
		t.Fatalf("told: %+v", told)
	}
	if c := h.DB.Campaign.Query().Where(campaign.TenantIDEQ(a.TenantID)).OnlyX(ctx); c.Status != "failed" {
		t.Errorf("the ad was started: %s", c.Status)
	}
}

func TestTheOwnerTicksAPointNobodyCanRead(t *testing.T) {
	h, f, a := setupFixture(t)
	h.DB.ServiceConfig.Create().SetTenantID(a.TenantID).SetConfigKey(KeyAutoFix).SetConfigValue("off").ExecX(context.Background())
	const point = "meta.whatsapp:p1"
	if it := find(t, page(t, h, a, http.MethodGet, "", "").Items, point); it.Status != StatusInfo || !it.Confirm || it.ConfirmedAt != "" {
		t.Fatalf("before: %+v", it)
	}
	if it := find(t, page(t, h, a, http.MethodPost, "", `{"item":"`+point+`","done":true}`).Items, point); it.Status != StatusOK || it.ConfirmedAt == "" {
		t.Fatalf("ticked: %+v", it)
	}
	if it := find(t, page(t, h, a, http.MethodGet, "?refresh=1", "").Items, point); it.Status != StatusOK {
		t.Fatalf("the tick must last: %+v", it)
	}
	// A tick never hides what the platform itself says is wrong.
	page(t, h, a, http.MethodPost, "", `{"item":"meta.pixel","done":true}`)
	if it := find(t, page(t, h, a, http.MethodGet, "", "").Items, "meta.pixel"); it.Status != StatusAction {
		t.Errorf("a tick hid a fault: %+v", it)
	}
	if it := find(t, page(t, h, a, http.MethodPost, "", `{"item":"`+point+`","done":false}`).Items, point); it.Status != StatusInfo || it.ConfirmedAt != "" {
		t.Errorf("taken back: %+v", it)
	}
	if len(f.writes) != 0 {
		t.Errorf("a tick wrote at Meta: %v", f.writes)
	}

	for body, want := range map[string]int{`{"item":"x","done":true}`: 400, `{`: 400} {
		r := httptest.NewRequest(http.MethodPost, "/x", strings.NewReader(body))
		r.Header.Set("X-Tenant-ID", a.TenantID.String())
		rc := chi.NewRouteContext()
		rc.URLParams.Add("id", a.ID.String())
		w := httptest.NewRecorder()
		h.Confirm(w, r.WithContext(context.WithValue(r.Context(), chi.RouteCtxKey, rc)))
		if w.Code != want {
			t.Errorf("%s: %d %s", body, w.Code, w.Body)
		}
	}
}

// The business's own website without the pixel is told with steps; a page on MarketFlow is fed by it.
func TestPixelThatHeardNothing(t *testing.T) {
	f := &fake{reads: metaReads()}
	f.reads[pixelsRead] = `{"data":[{"id":"55","name":"P"}]}`
	f.reads["/v27.0/dataset_quality"] = `{"web":[]}`
	in := metaIn(f.server(t))
	in.Portal = "https://market.example"
	want(t, metaChecklist(context.Background(), in), map[string]string{"meta.pixel": StatusWarning, "meta.conversions_api": StatusWarning})
	in.SendingTo = "55"
	it := find(t, metaChecklist(context.Background(), in), "meta.pixel")
	if it.Status != StatusInfo || !it.Confirm || len(it.Steps) < 3 || it.Link == nil || !strings.Contains(it.Detail, "digitika.example") {
		t.Errorf("own website without the pixel: %+v", it)
	}
	in.Website = "https://market.example/p/shop"
	want(t, metaChecklist(context.Background(), in), map[string]string{"meta.pixel": StatusOK, "meta.domain": StatusOK})
	// Meta took the only pixel away: nothing to send to, and the owner reads how to get it back.
	f.reads[pixelsRead] = `{"data":[{"id":"55","name":"P","is_unavailable":true}]}`
	in.SendingTo = ""
	if it := find(t, metaChecklist(context.Background(), in), "meta.conversions_api"); it.Fix != nil || len(it.Steps) == 0 || it.Link == nil {
		t.Errorf("no usable pixel: %+v", it)
	}
}
