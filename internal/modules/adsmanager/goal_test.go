package adsmanager

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/encryption"
	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/connectedaccount"
	"github.com/bengobox/marketflow-api/internal/integrations/meta"
)

const lockedAnswer = `{"error":{"message":"This request requires the user to take a pending action","code":31,"error_subcode":3858385,"error_user_msg":"We think someone may have tried to access your account without permission."}}`

// goalGraph is a Meta that knows one Page and one campaign.
type goalGraph struct {
	mu     sync.Mutex
	terms  string // leadgen_tos_accepted, "" when Meta does not say
	locked bool   // every change is answered with status 200 and code 31
	gone   bool
	calls  []string
	url    string
}

func (g *goalGraph) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	path := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
	b, _ := io.ReadAll(r.Body)
	form, _ := url.ParseQuery(string(b))
	switch {
	case r.Method != http.MethodGet:
		g.calls = append(g.calls, strings.TrimSpace(r.Method+" "+path+" "+form.Get("status")))
		if g.locked {
			_, _ = io.WriteString(w, lockedAnswer)
			return
		}
		g.gone = g.gone || r.Method == http.MethodDelete
		_, _ = io.WriteString(w, `{"success":true}`)
	case path == "77" && g.terms != "":
		_, _ = io.WriteString(w, `{"id":"77","leadgen_tos_accepted":`+g.terms+`}`)
	case path == "c1" && g.gone:
		_, _ = io.WriteString(w, `{"id":"c1","status":"DELETED"}`)
	case path == "c1":
		_, _ = io.WriteString(w, `{"id":"c1","status":"PAUSED"}`)
	default:
		_, _ = io.WriteString(w, `{"data":[]}`)
	}
}

// goalHandler is a tenant with an ad account and a Page, both with a token.
func goalHandler(t *testing.T, db *ent.Client, tid uuid.UUID, g *goalGraph) (*Handler, storedPlan) {
	t.Helper()
	ctx := context.Background()
	key, _ := encryption.GenerateKey()
	keys := encryption.NewKeyProvider(nil, key)
	tok, err := keys.Encrypt(ctx, "token")
	if err != nil {
		t.Fatal(err)
	}
	connect := func(kind, id string) string {
		return db.ConnectedAccount.Create().SetTenantID(tid).SetPlatform("meta").SetAccountType(kind).SetExternalID(id).SetDisplayName(kind).
			SetStatus("active").SetTokenCiphertext(tok).SetMetadata(map[string]any{"currency": "KES"}).SaveX(ctx).ID.String()
	}
	p := storedPlan{AdAccountConnID: connect("meta_ad_account", "act_9"), PageConnID: connect("facebook_page", "77")}
	t.Cleanup(func() { _, _ = db.ConnectedAccount.Delete().Where(connectedaccount.TenantIDEQ(tid)).Exec(ctx) })
	srv := httptest.NewServer(g)
	t.Cleanup(srv.Close)
	g.url = srv.URL
	return &Handler{DB: db, Keys: keys, Logger: zap.NewNop(), Meta: meta.NewClient("v27.0").WithBaseURL(srv.URL),
		PrivacyURL: func(*ent.Tenant) string { return "https://shop.example/privacy" }}, p
}

// Owner, 2026-12-28: an ad that was launched for engagement becomes a leads ad. It keeps its video,
// budget and days, the old campaign is removed at Meta, and the launch starts again.
func TestChangeGoalStartsTheLaunchAgain(t *testing.T) {
	db := runAdsDB(t)
	tid, vid := runAdsFixture(t, db, nil)
	ctx := context.Background()
	g := &goalGraph{terms: "false"}
	h, p := goalHandler(t, db, tid, g)
	now := time.Now().UTC()
	p.Currency, p.Budget, p.Days, p.Objective = "KES", 3250, 5, outcomeEngagement
	p.Start, p.End, p.Message = now.Add(-time.Hour), now.Add(-time.Hour).AddDate(0, 0, 5), "Minty clean"
	old := stored{Plan: p, State: State{Stage: StageFailed, FailedAt: StageAd, Attempts: 5, Error: "why", CampaignID: "c1", AdSetID: "as1", VideoID: "v1", CreativeID: "cr1", PaidOK: true}}
	id := db.Campaign.Create().SetTenantID(tid).SetName("Toothgel · WhatsApp chats · 28 Dec 2026").SetPlatform("meta").SetStatus(CampaignFailed).
		SetCreativeVersionID(vid).SetMetaCampaignID("c1").SetMetaAdsetID("as1").SetMetadata(map[string]any{"quote": "kept", "launch": old}).SaveX(ctx).ID
	press := func(in GoalInput, code int, word string) {
		t.Helper()
		if w := postJSON(h.ChangeGoal, tid, in, id.String()); w.Code != code || !strings.Contains(w.Body.String(), word) {
			t.Fatalf("%+v: %d %s", in, w.Code, w.Body)
		}
	}

	press(GoalInput{Objective: "engagement"}, 400, "invalid_request")
	press(GoalInput{Objective: GoalWhatsApp}, 409, "same_goal")
	press(GoalInput{Objective: GoalLeads}, 409, "lead_terms_required")
	g.terms, g.locked = "true", true
	press(GoalInput{Objective: GoalLeads}, 409, "facebook_needs_you")
	if c := db.Campaign.GetX(ctx, id); c.Status != CampaignFailed || launchOf(c).Plan.Objective != outcomeEngagement {
		t.Fatalf("a refused change changed the ad: %s %+v", c.Status, launchOf(c))
	}

	g.locked = false
	h.Meta = meta.NewClient("v27.0").WithBaseURL(g.url) // a new client, or Meta's 30 seconds between two changes are waited out
	press(GoalInput{Objective: GoalLeads, Start: true, Message: "Fill the form"}, 200, `"goal":"leads"`)
	c := db.Campaign.GetX(ctx, id)
	l := launchOf(c)
	if c.Status != CampaignLaunching || c.Name != "Toothgel · Leads · 28 Dec 2026" || c.MetaCampaignID != nil && *c.MetaCampaignID != "" || c.Metadata["quote"] != "kept" {
		t.Fatalf("record: %s %q %v", c.Status, c.Name, c.MetaCampaignID)
	}
	if l.State.Stage != StageCampaign || l.State.CampaignID != "" || l.State.VideoID != "v1" || !l.State.PaidOK || l.State.Attempts != 0 || l.Round != 1 {
		t.Fatalf("state: %+v round %d", l.State, l.Round)
	}
	if l.Plan.Objective != outcomeLeads || l.Plan.Message != "Fill the form" || l.Plan.PrivacyURL != "https://shop.example/privacy" || l.Plan.Budget != 3250 ||
		!l.Plan.Start.After(now) || l.Plan.End.Sub(l.Plan.Start) < 119*time.Hour {
		t.Fatalf("plan: %+v", l.Plan)
	}
	if !strings.HasSuffix(strings.Join(g.calls, ","), "DELETE c1") {
		t.Fatalf("calls: %v", g.calls)
	}

	// The worker had read the ad before the change and saves now: the old goal does not come back.
	if err := SaveLaunch(ctx, db, id, stored{Plan: p, State: State{Stage: StageReview, CampaignID: "c1"}}, CampaignLaunching); err != nil {
		t.Fatal(err)
	}
	if l = launchOf(db.Campaign.GetX(ctx, id)); l.Plan.Objective != outcomeLeads || l.State.Stage != StageCampaign {
		t.Fatalf("the old goal came back: %+v", l)
	}
	// Its own saves are kept.
	l.State.CampaignID = "c2"
	if err := SaveLaunch(ctx, db, id, l, CampaignLaunching); err != nil {
		t.Fatal(err)
	}
	if l = launchOf(db.Campaign.GetX(ctx, id)); l.State.CampaignID != "c2" || l.Round != 1 {
		t.Fatalf("the new launch is not saved: %+v", l)
	}
}

// A boost, 2026-12-28: its ad set was archived on Meta before the ad was made, and every "Try
// again" met the same refusal. The launch stops at once, and Try again makes the campaign anew.
func TestRetryAfterMetaArchivedTheAdSet(t *testing.T) {
	db := runAdsDB(t)
	tid, vid := runAdsFixture(t, db, nil)
	ctx := context.Background()
	h, p := goalHandler(t, db, tid, &goalGraph{})
	now := time.Now().UTC()
	p.Currency, p.Budget, p.Days, p.Objective, p.WhatsAppNumber = "KES", 3250, 5, outcomeSales, "254700000001"
	p.Start, p.End = now.Add(-time.Hour), now.Add(-time.Hour).AddDate(0, 0, 5)
	refused := &meta.GraphError{Status: 400, Code: 100, Message: "Invalid parameter: Archived Ad Sets may only contain archived or deleted Ads."}
	st, err := Step(ctx, &fakeGraph{adErrs: []error{refused}}, plan(now), State{Stage: StageAd, CampaignID: "c1", AdSetID: "as1", VideoID: "v1", CreativeID: "cr1", PaidOK: true},
		now, nil, func(context.Context, State) error { return nil })
	if err != nil || st.Stage != StageFailed || st.FailedAt != StageAd || st.Attempts != 0 || !strings.Contains(st.Error, "Try again") {
		t.Fatalf("state %+v, err %v", st, err)
	}
	id := db.Campaign.Create().SetTenantID(tid).SetName("Toothgel").SetPlatform("meta").SetStatus(CampaignFailed).SetCreativeVersionID(vid).
		SetMetaCampaignID("c1").SetMetaAdsetID("as1").SetMetadata(map[string]any{"launch": stored{Plan: p, State: st}}).SaveX(ctx).ID
	if w := postJSON(h.Retry, tid, nil, id.String()); w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	c := db.Campaign.GetX(ctx, id)
	l := launchOf(c)
	if c.Status != CampaignLaunching || l.State.Stage != StageCampaign || l.State.CampaignID != "" || l.State.AdSetID != "" || l.State.VideoID != "v1" || !l.State.PaidOK || l.Round != 1 {
		t.Fatalf("%s %+v round %d", c.Status, l.State, l.Round)
	}
	if l.Plan.Budget != 3250 || l.Plan.Objective != outcomeSales || !l.Plan.Start.After(now) {
		t.Fatalf("plan: %+v", l.Plan)
	}
}

// An ad MarketFlow did not launch cannot change its goal here.
func TestChangeGoalNeedsABoost(t *testing.T) {
	db := runAdsDB(t)
	tid, _ := runAdsFixture(t, db, nil)
	h, _ := goalHandler(t, db, tid, &goalGraph{})
	id := db.Campaign.Create().SetTenantID(tid).SetName("Plan only").SetPlatform("meta").SetStatus("draft").SaveX(context.Background()).ID
	if w := postJSON(h.ChangeGoal, tid, GoalInput{Objective: GoalLeads}, id.String()); w.Code != 409 || !strings.Contains(w.Body.String(), "not_a_boost") {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
}

// A live ad is boosted again with what is left of its budget and days.
func TestLeftOver(t *testing.T) {
	now := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	p := storedPlan{Currency: "KES", Budget: 3250, Days: 5, Start: now.AddDate(0, 0, -2), End: now.AddDate(0, 0, 3), Message: "m", AssetID: "a"}
	in, why := leftOver(p, 1000.4, now)
	if why != "" || in.Budget != 2249 || in.Days != 3 || in.Message != "m" || in.AssetID != "a" {
		t.Fatalf("left: %+v %q", in, why)
	}
	if _, why = leftOver(p, 3250, now); !strings.Contains(why, "whole budget") {
		t.Fatalf("spent: %q", why)
	}
	ended := p
	ended.End = now.Add(-time.Minute)
	if _, why = leftOver(ended, 0, now); !strings.Contains(why, "ended") {
		t.Fatalf("ended: %q", why)
	}
	p.BudgetMode, p.DailyBudget, p.End = BudgetDaily, 650, time.Time{}
	if in, why = leftOver(p, 9999, now); why != "" || in.Budget != 650 || !in.NoEndDate || !in.ConfirmNoEnd || in.BudgetMode != BudgetDaily {
		t.Fatalf("daily: %+v %q", in, why)
	}
}

func TestGoals(t *testing.T) {
	for goal, outcome := range objectives {
		if goalOf(outcome) != goal || boostGoals[goal] == "" {
			t.Errorf("%s and %s do not match", goal, outcome)
		}
	}
	boost := &ent.Campaign{CampaignType: "lead_gen", Metadata: map[string]any{"launch": stored{Plan: storedPlan{Objective: outcomeSales}}}}
	if GoalName(boost) != "Sales" || GoalName(&ent.Campaign{CampaignType: "lead_gen"}) != "" {
		t.Error("the goal of a boost is not named")
	}
	yes, no := true, false
	for _, c := range []struct {
		terms   *bool
		privacy string
		want    string
	}{{&yes, "https://a", ""}, {nil, "https://a", ""}, {&no, "https://a", needsLeadTerms}, {&yes, "", needsPrivacy}} {
		if got := formProblem(c.terms, c.privacy); got != c.want {
			t.Errorf("formProblem = %q, want %q", got, c.want)
		}
	}
}

// Sales opens WhatsApp like a chat ad, under Meta's sales objective; a goal or budget Meta refuses
// ends the launch at once with Meta's words, and so does an account Facebook has locked.
func TestLaunchSales(t *testing.T) {
	now := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	ctx := context.Background()
	p := plan(now)
	p.Objective = outcomeSales
	g := &fakeGraph{review: []string{"PENDING_REVIEW"}}
	st, _ := Step(ctx, g, p, State{}, now, hasMoney, keep)
	if st.Stage != StageReview || g.adSetInput.OptimizationGoal != "CONVERSATIONS" || g.adSetInput.DestinationType != "WHATSAPP" || !g.adSetInput.AllAudiences || g.creative.CTA != "WHATSAPP_MESSAGE" {
		t.Fatalf("%+v ad set %+v creative %+v", st, g.adSetInput, g.creative)
	}
	// Meta takes the customer lifecycle answer on sales ad sets only.
	chats := &fakeGraph{review: []string{"PENDING_REVIEW"}}
	if _, err := Step(ctx, chats, plan(now), State{}, now, hasMoney, keep); err != nil || chats.adSetInput.AllAudiences {
		t.Fatalf("an engagement ad set: %v %+v", err, chats.adSetInput)
	}

	locked := &meta.GraphError{Status: 200, Code: 31, Message: "confirm it is you"}
	g = &fakeGraph{review: []string{"PAUSED"}, adErrs: []error{errors.Join(errors.New("meta ad"), locked)}}
	st, _ = Step(ctx, g, p, State{Stage: StageAd, CampaignID: "c1", AdSetID: "as1", CreativeID: "cr1"}, now, hasMoney, keep)
	if st.Stage != StageFailed || st.FailedAt != StageAd || !strings.HasPrefix(st.Error, needsOwner) || retryable(CampaignFailed, st) != nil {
		t.Fatalf("a locked account: %+v", st)
	}

	refused := &refusingSet{fakeGraph: &fakeGraph{}, words: "This destination type is not allowed"}
	st, _ = Step(ctx, refused, p, State{Stage: StageAdSet, CampaignID: "c1"}, now, hasMoney, keep)
	if st.Stage != StageFailed || refused.tries != 1 || !strings.Contains(st.Error, "destination") {
		t.Fatalf("a refused ad set: %+v, %d tries", st, refused.tries)
	}
}

type refusingSet struct {
	*fakeGraph
	tries int
	words string
}

func (g *refusingSet) CreateAdSet(context.Context, string, string, meta.AdSetInput) (string, error) {
	g.tries++
	return "", &meta.GraphError{Status: 400, Code: 100, Message: g.words}
}

const noNumber = "Invalid parameter: Your Page is not linked to a WhatsApp account. Connect a WhatsApp Business account to drive traffic to WhatsApp."

// A boost, 2026-12-30: the Page had no WhatsApp number linked, which Meta says only when the
// ad set is made. The launch stops at once and says what to do; a website ad is not held back by it.
func TestLaunchWithoutWhatsAppNumber(t *testing.T) {
	now := time.Date(2026, 12, 30, 8, 0, 0, 0, time.UTC)
	p := plan(now)
	p.Objective = outcomeSales
	g := &refusingSet{fakeGraph: &fakeGraph{}, words: noNumber}
	st, _ := Step(context.Background(), g, p, State{Stage: StageAdSet, CampaignID: "c1"}, now, hasMoney, keep)
	if st.Stage != StageFailed || st.FailedAt != StageAdSet || g.tries != 1 || !strings.HasPrefix(st.Error, needsWhatsApp) || !strings.Contains(st.Error, WhatsAppLinkURL) {
		t.Fatalf("%+v, %d tries", st, g.tries)
	}
	c := &ent.Campaign{Status: CampaignFailed, Metadata: map[string]any{"launch": stored{Plan: storedPlan{Objective: outcomeSales}, State: st}}}
	if left := Unfinished(c); left == nil || !left.CanRetry || left.Remedy == nil || left.Remedy.Code != RemedyWhatsApp {
		t.Fatalf("%+v", left)
	}
	if m, _ := view(c)["remedy"].(*Remedy); m == nil || m.Links[0].URL != WhatsAppLinkURL || view(c)["retryable"] != true {
		t.Fatalf("%v", view(c))
	}
	// A launch that failed before this version keeps Meta's words only: it is known by them too.
	if !whatsAppMissing("Meta did not accept the audience, budget or goal of this ad: "+noNumber) || whatsAppMissing("This destination type is not allowed") {
		t.Fatal("Meta's words are not read")
	}
}

func TestStartGoal(t *testing.T) {
	const page = "https://shop.example/p/1"
	for _, c := range []struct {
		want, form string
		missing    bool
		link       string
		goal, says string
	}{
		{GoalLeads, "", false, page, GoalLeads, ""},
		{GoalLeads, "", true, page, GoalLeads, ""},
		{GoalLeads, needsLeadTerms, false, page, GoalSales, LeadTermsURL},
		{GoalLeads, needsLeadTerms, true, page, GoalTraffic, WhatsAppLinkURL},
		{GoalLeads, needsLeadTerms, true, "", GoalSales, WhatsAppLinkURL},
		{GoalSales, "", false, page, GoalSales, ""},
		{GoalSales, "", true, page, GoalTraffic, WhatsAppLinkURL},
		{GoalWhatsApp, "", true, "", GoalWhatsApp, WhatsAppLinkURL},
		{GoalTraffic, "", true, page, GoalTraffic, ""},
	} {
		goal, note := startGoal(c.want, c.form, c.missing, c.link)
		if goal != c.goal || !strings.Contains(note, c.says) || (c.says == "") != (note == "") {
			t.Errorf("%+v: %s, %q", c, goal, note)
		}
	}
}

// What Meta answered about the Page's WhatsApp number is kept on the Page, and the next ad nobody chose
// a goal for starts with one that can run.
func TestMissingWhatsAppNumberIsRemembered(t *testing.T) {
	db := runAdsDB(t)
	tid, vid := runAdsFixture(t, db, nil)
	ctx := context.Background()
	h, p := goalHandler(t, db, tid, &goalGraph{terms: "false"})
	h.AdLink = func(context.Context, *ent.CreativeVersion, string) string { return "https://shop.example/p/1" }
	w := &Worker{DB: db, Logger: zap.NewNop()}
	open := func() (out BoostPreset) {
		t.Helper()
		getForm(t, h.BoostPresetFor, tid, "version_id="+vid.String(), &out)
		return out
	}

	p.Objective = outcomeSales
	w.noteWhatsApp(ctx, p, false, State{Stage: StageFailed, Error: needsWhatsApp + noNumber})
	if got := open(); got.Objective != GoalTraffic || !got.WhatsAppMissing || got.WhatsAppLinkURL != WhatsAppLinkURL || got.Link == "" || !strings.Contains(got.GoalNote, LeadTermsURL) {
		t.Fatalf("form after the refusal: %+v", got)
	}
	if wp, err := h.waPlan(ctx, tid, vid, 5000, 7, "", 0, ""); err != nil || wp.Objective != GoalTraffic || !strings.HasPrefix(wp.Input.Link, "https://") || wp.Input.PrivacyURL != "" {
		t.Fatalf("Run ads after the refusal: %+v %v", wp, err)
	}
	// Somebody who picks Sales may have linked the number since: told, not stopped.
	if wp, err := h.waPlan(ctx, tid, vid, 5000, 7, "", 0, GoalSales); err != nil || wp.Objective != GoalSales || wp.Problem != "" || !strings.Contains(wp.Note, WhatsAppLinkURL) {
		t.Fatalf("picked Sales: %+v %v", wp, err)
	}

	// A website ad says nothing about the number; one that opens WhatsApp and was taken does.
	site := p
	site.Objective = outcomeTraffic
	w.noteWhatsApp(ctx, site, false, State{Stage: StageVideo, AdSetID: "as1"})
	if got := open(); !got.WhatsAppMissing {
		t.Fatal("a website ad cleared the note")
	}
	w.noteWhatsApp(ctx, p, false, State{Stage: StageVideo, AdSetID: "as1"})
	if got := open(); got.WhatsAppMissing || got.Objective != GoalSales {
		t.Fatalf("after Meta took one: %+v", got)
	}
}

// The Boost form starts with Leads. When Meta would refuse a form ad it starts with Sales and says
// why, never with engagement (owner, 2026-12-28).
func TestBoostPresetFallsBackToSales(t *testing.T) {
	db := runAdsDB(t)
	tid, vid := runAdsFixture(t, db, nil)
	g := &goalGraph{terms: "true"}
	h, _ := goalHandler(t, db, tid, g)
	open := func() (p BoostPreset) {
		t.Helper()
		getForm(t, h.BoostPresetFor, tid, "version_id="+vid.String(), &p)
		return p
	}
	if p := open(); p.Objective != GoalLeads || p.GoalNote != "" || p.LeadTermsURL != "" {
		t.Fatalf("form possible: %+v", p)
	}
	g.terms = "false"
	if p := open(); p.Objective != GoalSales || !strings.Contains(p.GoalNote, LeadTermsURL) || p.LeadTermsURL != LeadTermsURL {
		t.Fatalf("terms not accepted: %+v", p)
	}
	// Run ads takes the same way, and tells a goal somebody picked what is missing.
	ctx := context.Background()
	if wp, err := h.waPlan(ctx, tid, vid, 5000, 7, "", 0, ""); err != nil || wp.Objective != GoalSales || wp.Note == "" || wp.Problem != "" {
		t.Fatalf("default goal: %+v %v", wp, err)
	}
	if wp, err := h.waPlan(ctx, tid, vid, 5000, 7, "", 0, GoalLeads); err != nil || wp.Objective != GoalLeads || wp.Problem == "" {
		t.Fatalf("picked goal: %+v %v", wp, err)
	}
	g.terms = "" // Meta did not say: nothing is stopped
	if p := open(); p.Objective != GoalLeads || p.GoalNote != "" {
		t.Fatalf("terms unknown: %+v", p)
	}
	var in BoostInput
	if err := json.Unmarshal([]byte(`{"objective":"engagement"}`), &in); err != nil || objectives[in.Objective] != "" {
		t.Fatal("engagement is no goal of the form")
	}
}
