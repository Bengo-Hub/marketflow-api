package funnels

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent/funnel"
	"github.com/bengobox/marketflow-api/internal/platform/compliance"
)

// pageReader blocks a page that says "cure" and remembers what it read.
type pageReader struct{ read [][]compliance.Line }

func (f *pageReader) Review(_ context.Context, _ uuid.UUID, lines []compliance.Line, _, _ string) (compliance.Verdict, error) {
	f.read = append(f.read, lines)
	for _, l := range lines {
		if strings.Contains(l.Text, "cure") {
			return compliance.Verdict{Status: compliance.StatusBlocked, Full: true, Findings: []compliance.Finding{{Line: l.Key, Blocks: true, Reason: "It promises a cure."}}}, nil
		}
	}
	return compliance.Verdict{Status: compliance.StatusPass, Full: true}, nil
}

func (f *pageReader) MediaWords(context.Context, uuid.UUID, string, bool) (compliance.Words, error) {
	return compliance.Words{}, nil
}

func TestPageIsReadWhenItGoesPublic(t *testing.T) {
	db := openRetentionDB(t)
	ctx := context.Background()
	tid := uuid.New()
	db.Tenant.Create().SetID(tid).SetName("FC " + tid.String()).SetSlug("fc-" + tid.String()).ExecX(ctx)
	t.Cleanup(func() {
		_, _ = db.Funnel.Delete().Where(funnel.TenantID(tid)).Exec(ctx)
		_ = db.Tenant.DeleteOneID(tid).Exec(ctx)
	})
	r := &pageReader{}
	h := NewHandler(NewService(db, zap.NewNop()), zap.NewNop())
	h.Compliance = &compliance.Gate{AI: r, Logger: zap.NewNop()}
	router := chi.NewRouter()
	router.Put("/funnels/{id}", h.Update)
	router.Post("/funnels/{id}/publish", h.Publish)
	page := db.Funnel.Create().SetTenantID(tid).SetName("Aloe").SetSlug("aloe-" + tid.String()[:8]).
		SetMetadata(map[string]any{MetaHeadline: "Soft skin"}).
		SetSteps([]map[string]any{{"block_type": "form", "title": "The cure for acne", "cta_text": "Send"}}).SaveX(ctx)
	call := func(method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "/funnels/"+page.ID.String()+path, strings.NewReader(body))
		req.Header.Set("X-Tenant-ID", tid.String())
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		return w
	}

	// A draft is the owner's own business; publishing it is not.
	if w := call(http.MethodPut, "", `{"name":"Aloe gel"}`); w.Code != http.StatusOK || len(r.read) != 0 {
		t.Fatalf("draft: %d %s, read %d", w.Code, w.Body, len(r.read))
	}
	if w := call(http.MethodPost, "/publish", ""); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "compliance_review") {
		t.Fatalf("publish: %d %s", w.Code, w.Body)
	}
	if w := call(http.MethodPut, "", `{"status":"published"}`); w.Code != http.StatusConflict {
		t.Fatalf("publish by saving: %d", w.Code)
	}
	if w := call(http.MethodPut, "", `{"status":"published","steps":[{"block_type":"form","title":"Leave your details"}]}`); w.Code != http.StatusOK {
		t.Fatalf("fixed: %d %s", w.Code, w.Body)
	}

	// A public page is read again only when its words change.
	n := len(r.read)
	if w := call(http.MethodPut, "", `{"name":"Aloe vera","metadata":{"headline":"Soft skin","brand_color":"#112233"}}`); w.Code != http.StatusOK || len(r.read) != n {
		t.Fatalf("colour: %d, read %d", w.Code, len(r.read)-n)
	}
	if w := call(http.MethodPut, "", `{"landing_page_html":"<h1>The cure</h1>"}`); w.Code != http.StatusConflict {
		t.Fatalf("html: %d %s", w.Code, w.Body)
	}
	if got := db.Funnel.GetX(ctx, page.ID); got.LandingPageHTML != "" {
		t.Fatal("a refused page was saved")
	}
}

func TestPageWords(t *testing.T) {
	got := words([]map[string]any{{"title": "Order", "cta_text": "Send", "cta_url": "https://x.example"}},
		map[string]any{"headline": "Soft skin", "brand_color": "#fff", "ab_test": map[string]any{"b": map[string]any{"headline": "Softer skin"}}}, "<p>Hello</p>")
	keys := make([]string, 0, len(got))
	for _, l := range got {
		if l.Text != "" {
			keys = append(keys, l.Key)
		}
	}
	if want := "headline,version B headline,block 1 title,block 1 cta text,page"; strings.Join(keys, ",") != want {
		t.Fatalf("%v", keys)
	}
}
