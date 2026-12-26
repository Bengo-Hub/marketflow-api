// Package outletview keeps each outlet's records apart. A signed-in request made while an outlet
// is picked (or by someone limited to outlets) sees that outlet's contacts, leads, deals and
// campaigns only, and what it creates is tagged with the outlet in metadata.outlet_id.
//
// An outlet that was once a business of its own (tenant metadata outlet_profiles, written by the
// merge) shows its tagged records only. Any other outlet also shows the records that name no
// outlet, so a business that never used outlets sees everything.
//
// Workers, webhooks and service-to-service calls carry no scope and see the whole business.
package outletview

import (
	"context"
	"net/http"
	"strings"

	entsql "entgo.io/ent/dialect/sql"
	"entgo.io/ent/dialect/sql/sqljson"
	authclient "github.com/Bengo-Hub/shared-auth-client"
	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
)

// Key is the metadata key naming a record's outlet (the same one a merge stamps).
const Key = "outlet_id"

// profilesKey lists, on the tenant, the outlets that were merged in as businesses of their own.
const profilesKey = "outlet_profiles"

type viewKey struct{}
type writeKey struct{}

type view struct {
	outlet   string
	untagged bool
}

// With narrows reads made with ctx to outlet; untagged also keeps records naming no outlet.
func With(ctx context.Context, outlet string, untagged bool) context.Context {
	return context.WithValue(ctx, viewKey{}, view{outlet: outlet, untagged: untagged})
}

// Without drops the read scope, for figures of the whole business.
func Without(ctx context.Context) context.Context {
	return context.WithValue(ctx, viewKey{}, nil)
}

// Scope is the outlet reads are narrowed to, or "".
func Scope(ctx context.Context) string {
	v, _ := ctx.Value(viewKey{}).(view)
	return v.outlet
}

// Creating tags the records created with ctx with outlet.
func Creating(ctx context.Context, outlet string) context.Context {
	return context.WithValue(ctx, writeKey{}, outlet)
}

func creatingOutlet(ctx context.Context) string {
	s, _ := ctx.Value(writeKey{}).(string)
	return s
}

// IncludesUntagged reports whether outlet's view takes records naming no outlet: true unless the
// outlet was merged in as its own business. A lookup failure hides them.
func IncludesUntagged(ctx context.Context, db *ent.Client, tenantID uuid.UUID, outlet string) bool {
	t, err := db.Tenant.Get(ctx, tenantID)
	if err != nil {
		return false
	}
	profiles, _ := t.Metadata[profilesKey].(map[string]any)
	_, merged := profiles[outlet]
	return !merged
}

// Middleware reads the outlet the caller picked (X-Outlet-ID), held to the outlets they are
// limited to. It scopes GET requests, and every request of a limited caller; it tags what any
// request creates. Mount it after the tenant header is set.
func Middleware(db *ent.Client) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			outlet := strings.TrimSpace(r.Header.Get("X-Outlet-ID"))
			restricted := false
			if claims, ok := authclient.ClaimsFromContext(r.Context()); ok && claims != nil && claims.OutletRestricted() {
				restricted = true
				if outlet == "" || !claims.AllowsOutlet(outlet) {
					outlet = claims.RestrictedHomeOutlet()
				}
			}
			if _, err := uuid.Parse(outlet); err != nil || outlet == uuid.Nil.String() {
				next.ServeHTTP(w, r)
				return
			}
			ctx := Creating(r.Context(), outlet)
			if r.Method == http.MethodGet || restricted {
				tenantID, err := uuid.Parse(r.Header.Get("X-Tenant-ID"))
				untagged := err == nil && db != nil && IncludesUntagged(ctx, db, tenantID, outlet)
				ctx = With(ctx, outlet, untagged)
			}
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

// predicate keeps the rows of a metadata column that the view holds.
func predicate(v view) func(*entsql.Selector) {
	return func(s *entsql.Selector) {
		col := s.C("metadata")
		tagged := sqljson.ValueEQ(col, v.outlet, sqljson.Path(Key))
		if !v.untagged {
			s.Where(tagged)
			return
		}
		s.Where(entsql.Or(tagged, entsql.IsNull(col), entsql.Not(sqljson.HasKey(col, sqljson.Path(Key)))))
	}
}

// Register adds the read scope and the create tag to an ent client.
func Register(client *ent.Client) {
	client.Intercept(ent.InterceptFunc(func(next ent.Querier) ent.Querier {
		return ent.QuerierFunc(func(ctx context.Context, q ent.Query) (ent.Value, error) {
			if v, ok := ctx.Value(viewKey{}).(view); ok {
				p := predicate(v)
				switch query := q.(type) {
				case *ent.ContactQuery:
					query.Where(p)
				case *ent.LeadQuery:
					query.Where(p)
				case *ent.DealQuery:
					query.Where(p)
				case *ent.CampaignQuery:
					query.Where(p)
				case *ent.FunnelQuery:
					query.Where(p)
				case *ent.ActivityQuery:
					query.Where(p)
				case *ent.AccountQuery:
					query.Where(p)
				}
			}
			return next.Query(ctx, q)
		})
	}))
	client.Use(func(next ent.Mutator) ent.Mutator {
		return ent.MutateFunc(func(ctx context.Context, m ent.Mutation) (ent.Value, error) {
			outlet := creatingOutlet(ctx)
			if outlet != "" && m.Op().Is(ent.OpCreate) {
				if tagged, ok := m.(interface {
					Metadata() (map[string]interface{}, bool)
					SetMetadata(map[string]interface{})
				}); ok && ownsOutlet(m) {
					md, _ := tagged.Metadata()
					merged := map[string]interface{}{Key: outlet}
					for k, val := range md {
						if k != Key || val != "" {
							merged[k] = val
						}
					}
					tagged.SetMetadata(merged)
				}
			}
			return next.Mutate(ctx, m)
		})
	})
}

// ownsOutlet reports the records an outlet holds; other tables' metadata is left alone.
func ownsOutlet(m ent.Mutation) bool {
	switch m.(type) {
	case *ent.ContactMutation, *ent.LeadMutation, *ent.DealMutation, *ent.CampaignMutation,
		*ent.FunnelMutation, *ent.ActivityMutation, *ent.AccountMutation:
		return true
	}
	return false
}
