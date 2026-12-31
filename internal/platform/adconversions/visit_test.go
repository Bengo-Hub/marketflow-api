package adconversions

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/google/uuid"
	_ "github.com/jackc/pgx/v5/stdlib"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/outboxevent"
	"github.com/bengobox/marketflow-api/internal/ent/providersetting"
	"github.com/bengobox/marketflow-api/internal/ent/serviceconfig"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
)

const phone = "Mozilla/5.0 (Linux; Android 14; CUBOT NOTE 50) AppleWebKit/537.36 Chrome/131.0 Mobile Safari/537.36"

func visitor(kv ...string) http.Header {
	h := http.Header{}
	h.Set("User-Agent", phone)
	h.Set("CF-IPCountry", "KE")
	for i := 0; i < len(kv); i += 2 {
		h.Set(kv[i], kv[i+1])
	}
	return h
}

func TestMayTell(t *testing.T) {
	for name, c := range map[string]struct {
		h    http.Header
		want bool
	}{
		"a phone in Kenya":           {visitor(), true},
		"Do Not Track":               {visitor("DNT", "1"), false},
		"Global Privacy Control":     {visitor("Sec-GPC", "1"), false},
		"Germany wants consent":      {visitor("CF-IPCountry", "de"), false},
		"the United Kingdom as well": {visitor("CF-IPCountry", "GB"), false},
		"country not known":          {visitor("CF-IPCountry", "XX"), false},
		"no country at all":          {visitor("CF-IPCountry", ""), false},
		"Tor":                        {visitor("CF-IPCountry", "T1"), false},
		"no browser":                 {visitor("User-Agent", ""), false},
		"Facebook's own preview":     {visitor("User-Agent", "facebookexternalhit/1.1"), false},
		"a crawler":                  {visitor("User-Agent", "Mozilla/5.0 (compatible; Googlebot/2.1)"), false},
	} {
		if got := mayTell(c.h); got != c.want {
			t.Errorf("%s: %v", name, got)
		}
	}
}

func TestPageAndSiteOfALead(t *testing.T) {
	for _, c := range []struct {
		meta       map[string]string
		page, site string
	}{
		{map[string]string{"funnel_slug": "aloe gel", "tenant_slug": "shop"}, "/f/aloe%20gel", ""},
		{map[string]string{"tenant_slug": "shop", "referer": "https://Shop.example/contact?x=1"}, "/p/shop", "https://shop.example"},
		{map[string]string{"page": "/book/shop", "referer": "http://shop.example/"}, "/book/shop", ""},
		{map[string]string{"page": "https://evil.example"}, "", ""},
		{nil, "", ""},
	} {
		str := func(k string) string { return c.meta[k] }
		if p, s := pageOf(str), siteOf(str("referer")); p != c.page || s != c.site {
			t.Errorf("%v: page %q, site %q", c.meta, p, s)
		}
	}
}

// One ad click is told once, and only where visits are switched on and there is a pixel for it.
func TestReportVisitOncePerClick(t *testing.T) {
	sqlDB, err := sql.Open("pgx", "postgres://postgres:postgres@localhost:5432/marketflow?sslmode=disable")
	if err != nil || sqlDB.Ping() != nil {
		t.Skip("local postgres unavailable")
	}
	db := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.Postgres, sqlDB)))
	ctx, tid := context.Background(), uuid.New()
	t.Cleanup(func() {
		_, _ = db.OutboxEvent.Delete().Where(outboxevent.TenantID(tid)).Exec(ctx)
		_, _ = db.ProviderSetting.Delete().Where(providersetting.TenantIDEQ(tid.String())).Exec(ctx)
		_, _ = db.ServiceConfig.Delete().Where(serviceconfig.TenantID(tid)).Exec(ctx)
		_ = db.Close()
	})
	report := func(h http.Header, c Click) bool {
		t.Helper()
		ok, err := ReportVisit(ctx, db, tid, h, c)
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	set := func(v string) {
		t.Helper()
		if err := svcconfig.SetTenant(ctx, db, tid, KeyVisits, v, "test"); err != nil {
			t.Fatal(err)
		}
	}
	click := Click{Fbclid: "IwAR-1", Page: "/p/shop"}
	set("on")
	if report(visitor(), click) {
		t.Fatal("a business without a pixel has nobody to tell")
	}
	db.ProviderSetting.Create().SetTenantID(tid.String()).SetProviderType("meta_ads").SetProviderName("capi").SetKey("pixel_id").SetValue("55").SetIsActive(true).ExecX(ctx)
	if _, err := db.ServiceConfig.Delete().Where(serviceconfig.TenantID(tid)).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	if report(visitor(), click) {
		t.Fatal("nobody switched it on, and still told")
	}
	set("on")
	if report(visitor(), Click{Page: "/p/shop"}) || report(visitor("DNT", "1"), click) || report(visitor(), Click{Ttclid: "tt-1", Page: "/p/shop"}) {
		t.Fatal("told without an ad click, against the visitor's wish, or to a platform that is not connected")
	}
	if !report(visitor(), click) || report(visitor(), click) {
		t.Fatal("one click is told once")
	}
	var env struct {
		Payload Event `json:"payload"`
	}
	row := db.OutboxEvent.Query().Where(outboxevent.TenantID(tid)).OnlyX(ctx)
	if err := json.Unmarshal(row.Payload, &env); err != nil {
		t.Fatal(err)
	}
	ev := env.Payload
	if ev.EventName != Visit || ev.Fbclid != "IwAR-1" || ev.Page != "/p/shop" || ev.UserAgent != phone || ev.ConversionID != row.ID.String() ||
		ev.Email != "" || ev.Phone != "" {
		t.Errorf("event %+v", ev)
	}
	if at, err := time.Parse(time.RFC3339, ev.SeenAt); err != nil || time.Since(at) > time.Minute {
		t.Errorf("seen at %q", ev.SeenAt)
	}
	set("off")
	if report(visitor(), Click{Fbclid: "IwAR-2", Page: "/p/shop"}) {
		t.Error("switched off, and still told")
	}
}
