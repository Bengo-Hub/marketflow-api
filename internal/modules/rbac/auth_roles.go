package rbac

import "github.com/bengobox/marketflow-api/internal/rolesync"

// ServiceTag is MarketFlow's service name and role scope in auth-api's role registry.
const ServiceTag = "marketflow"

// ssoRoles are MarketFlow's own SSO roles (scope marketflow). Invites grant them instead of the
// organisation-wide admin; the caller sync maps them back to MarketFlow roles (audit MF #3).
var ssoRoles = []struct{ code, name, desc, local string }{
	{"marketflow_admin", "MarketFlow admin", "MarketFlow settings, integrations, team, autopilot and lead export", RoleTenantAdmin},
	{"marketflow_member", "MarketFlow member", "Day-to-day marketing in MarketFlow: create, approve, boost, post, reply", RoleMember},
	// Least privilege for the Meta App Review account; never admin tier (maps to app_reviewer).
	{"marketflow_reviewer", "MarketFlow app reviewer", "Meta App Review access: connect Facebook and Instagram, boost, post, reply, view leads and results", RoleAppReviewer},
}

// SSOCatalogue is the catalogue pushed to auth-api's POST /api/v1/s2s/roles/sync (internal/rolesync,
// idempotent by role code): the three SSO roles, scope marketflow, each with the permission codes of
// the MarketFlow role it maps to (RoleGrants). The app reviewer holds none; its allow-list decides.
// Auth only records the permissions.
func SSOCatalogue() []rolesync.Role {
	perms := Permissions()
	out := make([]rolesync.Role, 0, len(ssoRoles))
	for _, r := range ssoRoles {
		var codes []string
		for _, p := range perms {
			if RoleGrants(r.local, p.Code) {
				codes = append(codes, p.Code)
			}
		}
		out = append(out, rolesync.Role{Code: r.code, Name: r.name, Description: r.desc, Scope: ServiceTag, Permissions: codes})
	}
	return out
}
