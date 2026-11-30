package admin

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/bengobox/marketflow-api/internal/ent/serviceconfig"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"
)

func TestServiceConfigCreatesPlatformRowAndResetsOverride(t *testing.T) {
	db, _ := openCostReportDB(t)
	ctx := context.Background()
	h := NewServiceConfigHandler(db, zap.NewNop())
	r := chi.NewRouter()
	r.Put("/service-config/{key}", h.UpsertPlatformSetting)
	r.Put("/service-config/tenant/{tenantId}/{key}", h.UpsertTenantSetting)
	r.Delete("/service-config/tenant/{tenantId}/{key}", h.DeleteTenantSetting)
	call := func(method, path, body string) int {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(method, path, strings.NewReader(body)))
		return w.Code
	}

	key := "test.created_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	t.Cleanup(func() { db.ServiceConfig.Delete().Where(serviceconfig.ConfigKey(key)).ExecX(ctx) })

	// A key with no platform row is created (it used to answer 404), with the type asked for.
	if code := call(http.MethodPut, "/service-config/"+key, `{"config_value":"5","config_type":"int"}`); code != http.StatusOK {
		t.Fatalf("create platform default = %d", code)
	}
	row := db.ServiceConfig.Query().Where(serviceconfig.ConfigKey(key), serviceconfig.TenantIDIsNil()).OnlyX(ctx)
	if row.ConfigValue != "5" || row.ConfigType != "int" {
		t.Fatalf("created row = %q %q", row.ConfigValue, row.ConfigType)
	}
	// Saving again updates the same row.
	if code := call(http.MethodPut, "/service-config/"+key, `{"config_value":"6"}`); code != http.StatusOK {
		t.Fatalf("update platform default = %d", code)
	}
	if n := db.ServiceConfig.Query().Where(serviceconfig.ConfigKey(key), serviceconfig.TenantIDIsNil()).CountX(ctx); n != 1 {
		t.Fatalf("platform rows = %d, want 1", n)
	}

	tid := uuid.New()
	if code := call(http.MethodPut, "/service-config/tenant/"+tid.String()+"/"+key, `{"config_value":"9"}`); code != http.StatusOK {
		t.Fatalf("tenant override = %d", code)
	}
	if code := call(http.MethodDelete, "/service-config/tenant/"+tid.String()+"/"+key, ""); code != http.StatusNoContent {
		t.Fatalf("reset = %d", code)
	}
	if db.ServiceConfig.Query().Where(serviceconfig.ConfigKey(key), serviceconfig.TenantID(tid)).ExistX(ctx) {
		t.Fatal("override still there after reset")
	}
	if !db.ServiceConfig.Query().Where(serviceconfig.ConfigKey(key), serviceconfig.TenantIDIsNil()).ExistX(ctx) {
		t.Fatal("reset removed the platform default")
	}
	// Resetting again is harmless.
	if code := call(http.MethodDelete, "/service-config/tenant/"+tid.String()+"/"+key, ""); code != http.StatusNoContent {
		t.Fatalf("second reset = %d", code)
	}
}
