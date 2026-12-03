package app

import (
	"context"

	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/modules/rbac"
	"github.com/bengobox/marketflow-api/internal/rolesync"
)

// newRoleSync builds the syncer that pushes MarketFlow's SSO roles to auth-api (internal/rolesync):
// in the background at every start, retried with backoff, never blocking.
func newRoleSync(authURL, apiKey string, log *zap.Logger) *rolesync.Syncer {
	return rolesync.New(rolesync.Config{AuthURL: authURL, APIKey: apiKey, Service: rbac.ServiceTag,
		Log: zapRoleSyncLog(log.Named("rolesync"))},
		func(context.Context) ([]rolesync.Role, error) { return rbac.SSOCatalogue(), nil })
}

// zapRoleSyncLog adapts the role sync's log lines to zap.
func zapRoleSyncLog(log *zap.Logger) func(level, msg string, fields map[string]any) {
	return func(level, msg string, fields map[string]any) {
		zf := make([]zap.Field, 0, len(fields))
		for k, v := range fields {
			zf = append(zf, zap.Any(k, v))
		}
		switch level {
		case "error":
			log.Error(msg, zf...)
		case "warn":
			log.Warn(msg, zf...)
		default:
			log.Info(msg, zf...)
		}
	}
}
