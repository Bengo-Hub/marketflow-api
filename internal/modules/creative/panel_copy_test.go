package creative

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent/creativeasset"
)

func TestPanelFits(t *testing.T) {
	for _, c := range []struct {
		w, h   int
		format string
		want   bool
	}{
		{720, 1280, "1920x1080", true}, {720, 1280, "1080x1080", true}, {720, 1280, "1080x1920", false},
		{1920, 1080, "1080x1920", true}, {1920, 1080, "1920x1080", false}, {1080, 1350, "1080x1080", false},
		{0, 0, "1920x1080", false}, {720, 1280, "wide", false},
	} {
		if got := PanelFits(c.w, c.h, c.format); got != c.want {
			t.Errorf("%dx%d in %s: %v", c.w, c.h, c.format, got)
		}
	}
}

func TestLongHex(t *testing.T) {
	for in, want := range map[string]string{"#0a3": "#00aa33", "#00803c": "#00803c", "green": "", "": ""} {
		if got := longHex(in); got != want {
			t.Errorf("%q: %q", in, got)
		}
	}
}

// An uploaded video has no words of its own: its panel shows the offering it is about, in the brand's
// colour. The copy is made once, starts again after a failure, and is refused after three.
func TestPanelCopy(t *testing.T) {
	db := openDB(t)
	ctx := context.Background()
	tid := newTenant(t, db)
	db.Tenant.Create().SetID(tid).SetName("Glow Shop").SetSlug("glow-" + tid.String()).SetBusinessType("retail").
		SetMetadata(map[string]any{"brand_primary_color": "#0a3"}).ExecX(ctx)
	t.Cleanup(func() { _ = db.Tenant.DeleteOneID(tid).Exec(ctx) })
	b := db.CreativeBrief.Create().SetTenantID(tid).SetTitle("My clip").SetMetadata(map[string]any{"source": SourceUpload}).SaveX(ctx)
	v := db.CreativeVersion.Create().SetTenantID(tid).SetBriefID(b.ID).SetVersionNo(1).SetKind(KindVideo).SetTier("standard").
		SetFormat("1080x1920").SetStatus("approved").SetCopy(map[string]any{}).SaveX(ctx)
	src := db.CreativeAsset.Create().SetTenantID(tid).SetVersionID(v.ID).SetKind(AssetVideo).SetStorageKey("v/" + v.ID.String()).
		SetURL("https://media.example.com/v.mp4").SetWidth(720).SetHeight(1280).SetDurationMs(59_600).SaveX(ctx)

	job, starts := "", 0
	var asked map[string]any
	ai := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/creative/jobs/"+v.ID.String()+":reframe:1920x1080-panel"):
			if job == "" {
				http.NotFound(w, r)
				return
			}
			_, _ = w.Write([]byte(job))
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/internal/creative/reframe":
			starts++
			asked = nil
			_ = json.NewDecoder(r.Body).Decode(&asked)
			w.WriteHeader(http.StatusAccepted)
			_, _ = w.Write([]byte(`{"status":"running"}`))
		default:
			http.Error(w, r.URL.Path, http.StatusTeapot)
		}
	}))
	defer ai.Close()
	r := NewRenderer(db, ai.URL, "svc-key", zap.NewNop())
	about := PanelAbout{Offer: "Aloe toothgel", PhotoURL: "https://shop.example.com/gel.jpg"}

	if _, err := r.PanelCopy(ctx, src, "1920x1080", about); !errors.Is(err, ErrPanelPending) || starts != 1 {
		t.Fatalf("first call: %v, %d starts", err, starts)
	}
	p, _ := asked["panel"].(map[string]any)
	if asked["format"] != "1920x1080" || asked["source_url"] != src.URL || asked["tenant_id"] != tid.String() || p["headline"] != "Aloe toothgel" ||
		p["subline"] != "Glow Shop" || p["accent"] != "#00aa33" || p["photo_url"] != about.PhotoURL {
		t.Fatalf("asked %v", asked)
	}
	job = `{"status":"running","attempt":1}`
	if _, err := r.PanelCopy(ctx, src, "1920x1080", about); !errors.Is(err, ErrPanelPending) || starts != 1 {
		t.Fatalf("while it runs: %v, %d starts", err, starts)
	}
	job = `{"status":"failed","attempt":2,"error":"no disk"}`
	if _, err := r.PanelCopy(ctx, src, "1920x1080", about); !errors.Is(err, ErrPanelPending) || starts != 2 {
		t.Fatalf("a failed job starts again: %v, %d starts", err, starts)
	}
	job = `{"status":"failed","attempt":3,"error":"no disk"}`
	if _, err := r.PanelCopy(ctx, src, "1920x1080", about); !errors.Is(err, ErrPanelRefused) || !strings.Contains(err.Error(), "no disk") || starts != 2 {
		t.Fatalf("after three: %v, %d starts", err, starts)
	}
	job = `{"status":"done","attempt":3,"result":{"url":"https://media.example.com/p.mp4","key":"k/` + uuid.NewString() + `","bytes":9,"width":1920,"height":1080,"sha256":"x"}}`
	first, err := r.PanelCopy(ctx, src, "1920x1080", about)
	if err != nil || first.Kind != AssetRendition || first.Width != 1920 || first.DurationMs != 59_600 || first.Metadata["format"] != "1920x1080-panel" {
		t.Fatalf("copy %+v %v", first, err)
	}
	job = "" // the job is forgotten after two days, the copy is not
	again, err := r.PanelCopy(ctx, src, "1920x1080", about)
	if err != nil || again.ID != first.ID || starts != 2 {
		t.Fatalf("again: %v %v", again, err)
	}
	if n := db.CreativeAsset.Query().Where(creativeasset.TenantID(tid), creativeasset.KindEQ(AssetRendition)).CountX(ctx); n != 1 {
		t.Fatalf("copies stored: %d", n)
	}
	if _, err := r.PanelCopy(ctx, src, "1080x1920", about); !errors.Is(err, ErrPanelRefused) {
		t.Fatalf("the shape it has: %v", err)
	}
}

// A studio video's panel shows its own end card, and a business without colours still gets a copy.
func TestPanelCallUsesTheEndCard(t *testing.T) {
	db := openDB(t)
	ctx := context.Background()
	tid := newTenant(t, db)
	db.Tenant.Create().SetID(tid).SetName("Glow Shop").SetSlug("glow-" + tid.String()).SetBusinessType("retail").ExecX(ctx)
	t.Cleanup(func() { _ = db.Tenant.DeleteOneID(tid).Exec(ctx) })
	b := db.CreativeBrief.Create().SetTenantID(tid).SetTitle("Ad").SetOffering(map[string]any{"name": "Aloe toothgel"}).SaveX(ctx)
	v := db.CreativeVersion.Create().SetTenantID(tid).SetBriefID(b.ID).SetVersionNo(1).SetKind(KindVideoAd).SetTier("standard").SetFormat("1080x1920").
		SetStatus("approved").SetCopy(map[string]any{"headline": "Hook", "end_card": map[string]any{"headline": "Fresh every day", "cta": "Order today", "price": "KES 900"}}).SaveX(ctx)
	src := db.CreativeAsset.Create().SetTenantID(tid).SetVersionID(v.ID).SetKind(AssetVideo).SetStorageKey("v/" + v.ID.String()).
		SetURL("https://media.example.com/v.mp4").SetWidth(1080).SetHeight(1920).SetDurationMs(30_000).SaveX(ctx)
	r := NewRenderer(db, "http://unused.invalid", "svc-key", zap.NewNop())
	c, err := r.panelCall(ctx, src, "1080x1080", PanelAbout{})
	if err != nil || c.Panel.Headline != "Fresh every day" || c.Panel.CTA != "Order today" || c.Panel.Price != "KES 900" || c.Panel.Subline != "Glow Shop" || c.Panel.Accent != "" {
		t.Fatalf("panel %+v %v", c.Panel, err)
	}
	if _, err := db.CreativeVersion.UpdateOneID(v.ID).SetCopy(map[string]any{}).Save(ctx); err != nil {
		t.Fatal(err)
	}
	if c, err = r.panelCall(ctx, src, "1080x1080", PanelAbout{}); err != nil || c.Panel.Headline != "Aloe toothgel" {
		t.Fatalf("without words: %+v %v", c.Panel, err)
	}
}
