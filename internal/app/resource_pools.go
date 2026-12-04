package app

import (
	"net/http"

	"github.com/bengobox/marketflow-api/internal/modules/creative"
)

// poolAdminRoutes are the platform owner's brand resource pool routes (creative/resource_pool_admin.go).
func poolAdminRoutes(a *creative.PoolAdmin) struct{ List, StoreFile http.HandlerFunc } {
	return struct{ List, StoreFile http.HandlerFunc }{List: a.List, StoreFile: a.StoreFile}
}
