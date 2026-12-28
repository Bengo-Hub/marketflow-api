package adsetup

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	entsql "entgo.io/ent/dialect/sql"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/encryption"
	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/auditlog"
	"github.com/bengobox/marketflow-api/internal/integrations/meta"
	"github.com/bengobox/marketflow-api/internal/platform/adtier"
)

// fakeMetaGraph answers the reads the Meta optimiser makes, in the shapes Meta documents (Opportunity
// Score and Recommendations, v27.0), and records applies.
type fakeMetaGraph struct {
	mu      sync.Mutex
	applied []string
	refuse  bool
	noBiz   bool
	// recs replaces the recommendations answer when set.
	recs string
	// adSets are the account's active ad sets, by id, in the shape GET /act/adsets returns.
	adSets   []map[string]any
	posts    []string // ad set ids whose targeting was written, in order
	refuseAS bool
	query    url.Values // the last ad set list request
}

// adSet is one ad set of the fake account, its targeting kept as the last write left it.
func (f *fakeMetaGraph) adSet(id string) map[string]any {
	for _, s := range f.adSets {
		if s["id"] == id {
			return s
		}
	}
	return nil
}

func (f *fakeMetaGraph) server(t *testing.T) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		f.mu.Lock()
		defer f.mu.Unlock()
		id := p[strings.LastIndex(p, "/")+1:]
		switch {
		case strings.HasSuffix(p, "/search") && r.URL.Query().Get("type") == "adinterest":
			b, _ := json.Marshal(map[string]any{"data": []map[string]any{{"id": "id-" + r.URL.Query().Get("q"), "name": r.URL.Query().Get("q")}}})
			_, _ = w.Write(b)
			return
		case strings.HasSuffix(p, "/act_9/adsets"):
			f.query = r.URL.Query()
			b, _ := json.Marshal(map[string]any{"data": f.adSets})
			_, _ = w.Write(b)
			return
		case f.adSet(id) != nil && r.Method == http.MethodPost:
			_ = r.ParseForm()
			if f.refuseAS {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":{"message":"Invalid parameter","code":100}}`))
				return
			}
			var tg map[string]any
			if err := json.Unmarshal([]byte(r.PostForm.Get("targeting")), &tg); err != nil || len(tg) == 0 {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			f.adSet(id)["targeting"] = tg
			f.posts = append(f.posts, id)
			_, _ = w.Write([]byte(`{"success":true}`))
			return
		case f.adSet(id) != nil:
			b, _ := json.Marshal(map[string]any{"id": id, "targeting": f.adSet(id)["targeting"]})
			_, _ = w.Write(b)
			return
		case r.Method != http.MethodPost && strings.HasSuffix(p, "/act_9/recommendations") && f.recs != "":
			_, _ = w.Write([]byte(f.recs))
			return
		}
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(p, "/act_9/recommendations"):
			_ = r.ParseForm()
			if f.refuse {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":{"message":"stale recommendation","code":100}}`))
				return
			}
			f.applied = append(f.applied, r.PostForm.Get("recommendation_signature"))
			_, _ = w.Write([]byte(`{"success":true}`))
		case strings.HasSuffix(p, "/act_9/recommendations"):
			_, _ = w.Write([]byte(`{"data":[{"recommendations":[
				{"recommendation_signature":"sig-place","type":"AUTOMATIC_PLACEMENTS","object_ids":["c1"],"url":"https://adsmanager.facebook.com/x",
				 "recommendation_content":{"body":"Let Meta choose placements.","lift_estimate":"Up to 10% lower cost per result"}},
				{"recommendation_signature":"sig-scale","type":"SCALE_GOOD_CAMPAIGN","object_ids":["c2"],"url":"https://adsmanager.facebook.com/y",
				 "recommendation_content":{"body":"Add budget to a campaign that does well."}},
				{"recommendation_signature":"sig-frag","type":"FRAGMENTATION","object_ids":["c3","c4"],"url":"https://adsmanager.facebook.com/z",
				 "recommendation_content":{"body":"Combine similar ad sets."}}]}]}`))
		case strings.HasSuffix(p, "/act_9/insights"):
			_, _ = w.Write([]byte(`{"data":[
				{"ad_id":"a1","ad_name":"Fees video","campaign_id":"c1","campaign_name":"Fees","quality_ranking":"BELOW_AVERAGE_20","engagement_rate_ranking":"AVERAGE","conversion_rate_ranking":"BELOW_AVERAGE_35"},
				{"ad_id":"a2","ad_name":"Good ad","campaign_id":"c1","quality_ranking":"ABOVE_AVERAGE","engagement_rate_ranking":"AVERAGE","conversion_rate_ranking":"UNKNOWN"}]}`))
		case strings.HasSuffix(p, "/act_9"):
			if f.noBiz {
				_, _ = w.Write([]byte(`{"id":"act_9"}`))
				return
			}
			_, _ = w.Write([]byte(`{"id":"act_9","business":{"id":"biz1"}}`))
		case strings.HasSuffix(p, "/biz1/recommendations"):
			_, _ = w.Write([]byte(`{"data":[{"ad_account_id":"act_8","opportunity_score":40},{"ad_account_id":"act_9","opportunity_score":72}]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func metaAccount(t *testing.T, db *ent.Client, ctx context.Context, keys *encryption.KeyProvider) *ent.ConnectedAccount {
	t.Helper()
	tid := uuid.New()
	db.Tenant.Create().SetID(tid).SetName("Meta Test").SetSlug("mt-" + tid.String()[:8]).ExecX(ctx)
	tok, err := keys.Encrypt(ctx, "user-token")
	if err != nil {
		t.Fatal(err)
	}
	a := db.ConnectedAccount.Create().SetTenantID(tid).SetAccountType(typeMeta).SetPlatform("meta").SetExternalID("act_9").
		SetStatus("active").SetDisplayName("Meta Ads").SetTokenCiphertext(tok).SaveX(ctx)
	t.Cleanup(func() {
		_, _ = db.AuditLog.Delete().Where(auditlog.TenantIDEQ(tid)).Exec(ctx)
		_, _ = db.ConnectedAccount.Delete().Where(func(s *entsql.Selector) { s.Where(entsql.EQ("tenant_id", tid)) }).Exec(ctx)
		_, _ = db.Tenant.Delete().Where(func(s *entsql.Selector) { s.Where(entsql.EQ("id", tid)) }).Exec(ctx)
	})
	return a
}

func metaChanges(t *testing.T, db *ent.Client, ctx context.Context, a *ent.ConnectedAccount) map[string]Change {
	t.Helper()
	out := map[string]Change{}
	for _, r := range db.AuditLog.Query().Where(auditlog.SubjectIDEQ(a.ID), auditlog.EventEQ(EventOptimise)).AllX(ctx) {
		c := changeOf(r)
		out[c.Key] = c
	}
	return out
}

// Meta's recommendations and below-average ads become the campaign page's list, the opportunity
// score joins the score series, an applyable one waits for Approve (spend changes marked), the rest
// carry Meta's link and steps, and a second run adds nothing.
func TestMetaOptimiserListScoreAndApprove(t *testing.T) {
	db := autoDB(t)
	ctx := context.Background()
	key, err := encryption.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	keys := encryption.NewKeyProvider(nil, key)
	a := metaAccount(t, db, ctx, keys)
	f := &fakeMetaGraph{}
	srv := f.server(t)
	h := &Handler{DB: db, Keys: keys, Logger: zap.NewNop(), Gate: gateWith(adtier.AutoOptimise), Meta: meta.NewClient("v27.0").WithBaseURL(srv.URL)}
	o := &AutoOptimiser{H: h, Logger: zap.NewNop()}
	h.Auto = o

	// Without the plan feature nothing is read or logged.
	h.Gate = gateWith()
	if err := o.RunAccount(ctx, a); err != nil || len(metaChanges(t, db, ctx, a)) != 0 {
		t.Fatalf("ran without the plan: %v", err)
	}
	h.Gate = gateWith(adtier.AutoOptimise)
	for i := 0; i < 2; i++ {
		if err := o.RunAccount(ctx, a); err != nil {
			t.Fatal(err)
		}
	}
	got := metaChanges(t, db, ctx, a)
	if len(got) != 4 {
		t.Fatalf("changes %d: %+v", len(got), got)
	}
	place := got["meta_rec:AUTOMATIC_PLACEMENTS:c1"]
	if place.Status != ChangePending || place.Spend || place.Platform != "meta" || place.ApproveLabel != "Apply on Meta" || len(place.Links) != 1 {
		t.Fatalf("placements %+v", place)
	}
	if scale := got["meta_rec:SCALE_GOOD_CAMPAIGN:c2"]; scale.Status != ChangePending || !scale.Spend {
		t.Fatalf("scale must wait and be marked as spend: %+v", scale)
	}
	if frag := got["meta_rec:FRAGMENTATION:c3,c4"]; frag.Status != ChangeManual || len(frag.Steps) == 0 || frag.Links[0].URL != "https://adsmanager.facebook.com/z" {
		t.Fatalf("not applyable: %+v", frag)
	}
	rank := got["meta_rank:a1:quality,conversion"]
	if rank.Status != ChangeManual || rank.Kind != KindMetaRanking || len(rank.Steps) < 3 || !strings.Contains(rank.Links[0].URL, "selected_ad_ids=a1") {
		t.Fatalf("ranking %+v", rank)
	}
	fresh := db.ConnectedAccount.GetX(ctx, a.ID)
	if s := scoresOf(fresh); len(s.Account) != 1 || s.Account[0].Score != 0.72 {
		t.Fatalf("opportunity score %+v", s.Account)
	}

	// Approve applies the recommendation on Meta by its signature; Undo is not offered.
	row := db.AuditLog.Query().Where(auditlog.SubjectIDEQ(a.ID), payloadIs("key", "meta_rec:AUTOMATIC_PLACEMENTS:c1")).OnlyX(ctx)
	c, err := h.Decide(ctx, a.TenantID, row.ID, "approve", "owner@example.test")
	if err != nil || c.Status != ChangeApplied || c.CanUndo || len(f.applied) != 1 || f.applied[0] != "sig-place" || c.By != "owner@example.test" {
		t.Fatalf("approve %+v %v %v", c, err, f.applied)
	}
	// A stale one Meta refuses is kept as failed with the reason, and nothing changed.
	f.refuse = true
	row = db.AuditLog.Query().Where(auditlog.SubjectIDEQ(a.ID), payloadIs("key", "meta_rec:SCALE_GOOD_CAMPAIGN:c2")).OnlyX(ctx)
	if c, err := h.Decide(ctx, a.TenantID, row.ID, "approve", ""); err != nil || c.Status != ChangeFailed || c.Error == "" {
		t.Fatalf("refused apply %+v %v", c, err)
	}
	// Dismiss keeps it from coming back.
	row = db.AuditLog.Query().Where(auditlog.SubjectIDEQ(a.ID), payloadIs("key", "meta_rec:FRAGMENTATION:c3,c4")).OnlyX(ctx)
	if c, err := h.Decide(ctx, a.TenantID, row.ID, "dismiss", ""); err != nil || c.Status != ChangeDismissed {
		t.Fatalf("dismiss %+v %v", c, err)
	}
	f.refuse = false
	if err := o.RunAccount(ctx, a); err != nil {
		t.Fatal(err)
	}
	if n := db.AuditLog.Query().Where(auditlog.SubjectIDEQ(a.ID), auditlog.EventEQ(EventOptimise)).CountX(ctx); n != 4 {
		t.Fatalf("a decided change came back: %d rows", n)
	}
}

// Without a business portfolio there is no score, and the recommendations still show.
func TestMetaOptimiserWithoutPortfolio(t *testing.T) {
	db := autoDB(t)
	ctx := context.Background()
	key, _ := encryption.GenerateKey()
	keys := encryption.NewKeyProvider(nil, key)
	a := metaAccount(t, db, ctx, keys)
	f := &fakeMetaGraph{noBiz: true}
	srv := f.server(t)
	h := &Handler{DB: db, Keys: keys, Logger: zap.NewNop(), Gate: gateWith(adtier.AutoOptimise), Meta: meta.NewClient("v27.0").WithBaseURL(srv.URL)}
	o := &AutoOptimiser{H: h, Logger: zap.NewNop()}
	if err := o.RunAccount(ctx, a); err != nil {
		t.Fatal(err)
	}
	if len(metaChanges(t, db, ctx, a)) != 4 || len(scoresOf(db.ConnectedAccount.GetX(ctx, a.ID)).Account) != 0 {
		t.Fatal("recommendations missing or a score made up without a portfolio")
	}
}
