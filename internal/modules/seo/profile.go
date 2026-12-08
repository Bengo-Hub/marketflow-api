package seo

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/connectedaccount"
	"github.com/bengobox/marketflow-api/internal/integrations/gbp"
)

// GBP is the part of ordering's Business Profile routes MarketFlow uses (gbp.Client).
type GBP interface {
	Status(ctx context.Context, tenant string) (gbp.Status, error)
	Reviews(ctx context.Context, tenant string, since time.Time, pageToken string) (gbp.ReviewPage, error)
	ReplyTo(ctx context.Context, tenant, reviewID, comment string) error
	Performance(ctx context.Context, tenant string, from, to time.Time, metrics ...string) (gbp.Performance, error)
	Keywords(ctx context.Context, tenant string, from, to time.Time, pageToken string) (gbp.KeywordPage, error)
}

// AccountBusinessProfile is the ConnectedAccount row that says this tenant lets MarketFlow use its
// Business Profile (posts, reviews, numbers). It is a reference to ordering's connection: the
// location id and its name as a display snapshot, no token. Ordering keeps the token.
const AccountBusinessProfile = "google_business_location"

// Business Profile states the page shows.
const (
	ProfileConnected     = "connected"      // ordering has a location; MarketFlow may be linked to it
	ProfileNotConnected  = "not_connected"  // connect it in the ordering app's Google settings
	ProfileWaitingGoogle = "waiting_google" // Google has not granted the platform API access yet
	ProfileUnavailable   = "unavailable"    // ordering could not be read just now
)

// ProfileStatus is the Business Profile line of the SEO page.
type ProfileStatus struct {
	State        string `json:"state"`
	Message      string `json:"message"`
	LocationName string `json:"location_name,omitempty"`
	ReviewURL    string `json:"review_url,omitempty"`
	// Linked: the tenant has said MarketFlow may use the profile (AccountBusinessProfile row).
	Linked    bool   `json:"linked"`
	AccountID string `json:"account_id,omitempty"`
}

// readProfile reads ordering's status once. gbp_not_approved is shown as waiting for Google and
// never retried (the gbp client treats it as final).
func readProfile(ctx context.Context, c GBP, tid uuid.UUID) (ProfileStatus, gbp.Status) {
	if c == nil {
		return ProfileStatus{State: ProfileUnavailable, Message: "The Business Profile link is not set up on this server."}, gbp.Status{}
	}
	st, err := c.Status(ctx, tid.String())
	switch {
	case gbp.NotApproved(err):
		return ProfileStatus{State: ProfileWaitingGoogle, Message: "Waiting for Google access. Google is reviewing our Business Profile API request; nothing to do on your side."}, st
	case gbp.NotConnected(err), err == nil && !st.Connected:
		return ProfileStatus{State: ProfileNotConnected, Message: "Connect your Google Business Profile in the ordering admin under Integrations, Google, then pick your location."}, st
	case err != nil:
		return ProfileStatus{State: ProfileUnavailable, Message: "The Business Profile could not be read just now. It is checked again on your next visit."}, st
	}
	return ProfileStatus{State: ProfileConnected, Message: "Connected to " + st.LocationName + ".", LocationName: st.LocationName, ReviewURL: st.ReviewURL}, st
}

// linkedProfile is the tenant's active AccountBusinessProfile row, nil when it has none.
func linkedProfile(ctx context.Context, db *ent.Client, tid uuid.UUID) (*ent.ConnectedAccount, error) {
	a, err := db.ConnectedAccount.Query().Where(connectedaccount.TenantIDEQ(tid),
		connectedaccount.AccountTypeEQ(AccountBusinessProfile), connectedaccount.StatusEQ("active")).First(ctx)
	if ent.IsNotFound(err) {
		return nil, nil
	}
	return a, err
}

// linkProfile keeps one reference row per tenant, pointing at the location ordering reports.
func linkProfile(ctx context.Context, db *ent.Client, tid uuid.UUID, st gbp.Status, by *uuid.UUID) (*ent.ConnectedAccount, error) {
	existing, err := db.ConnectedAccount.Query().Where(connectedaccount.TenantIDEQ(tid),
		connectedaccount.AccountTypeEQ(AccountBusinessProfile)).First(ctx)
	if err != nil && !ent.IsNotFound(err) {
		return nil, err
	}
	meta := map[string]any{"via": "ordering", "place_id": st.PlaceID}
	if existing != nil {
		return existing.Update().SetExternalID(st.LocationID).SetDisplayName(st.LocationName).
			SetStatus("active").SetMetadata(mergeMeta(existing.Metadata, meta)).Save(ctx)
	}
	c := db.ConnectedAccount.Create().SetTenantID(tid).SetPlatform("google").SetAccountType(AccountBusinessProfile).
		SetExternalID(st.LocationID).SetDisplayName(st.LocationName).SetMetadata(meta)
	if by != nil {
		c.SetConnectedBy(*by)
	}
	return c.Save(ctx)
}

func mergeMeta(old, add map[string]any) map[string]any {
	out := make(map[string]any, len(old)+len(add))
	for k, v := range old {
		out[k] = v
	}
	for k, v := range add {
		out[k] = v
	}
	return out
}
