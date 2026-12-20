package seo

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/connectedaccount"
	"github.com/bengobox/marketflow-api/internal/integrations/gbp"
)

// GBP is the part of the Business Profile client the SEO page and the review sync use (gbp.Client).
type GBP interface {
	Status(ctx context.Context, tenant string) (gbp.Status, error)
	Reviews(ctx context.Context, tenant string, since time.Time, pageToken string) (gbp.ReviewPage, error)
	ReplyTo(ctx context.Context, tenant, reviewID, comment string) error
	Performance(ctx context.Context, tenant string, from, to time.Time, metrics ...string) (gbp.Performance, error)
	Keywords(ctx context.Context, tenant string, from, to time.Time, pageToken string) (gbp.KeywordPage, error)
}

// AccountBusinessProfile is the tenant's Business Profile connection row (gbp.AccountType): the
// tokens as ciphertext and the chosen location. Connecting it is the business's consent for
// MarketFlow to read reviews, post and update the profile.
const AccountBusinessProfile = gbp.AccountType

// Business Profile states the page shows.
const (
	ProfileConnected     = "connected"      // a location is chosen
	ProfileNotConnected  = "not_connected"  // connect it, or pick a location
	ProfileWaitingGoogle = "waiting_google" // Google has not granted the platform API access yet
	ProfileUnavailable   = "unavailable"    // the connection could not be read just now
)

// ConnectPath is the route that returns Google's consent link.
const ConnectPath = "/api/v1/integrations/google-business/authorize"

// ProfileStatus is the Business Profile line of the SEO page.
type ProfileStatus struct {
	State        string `json:"state"`
	Message      string `json:"message"`
	LocationName string `json:"location_name,omitempty"`
	ReviewURL    string `json:"review_url,omitempty"`
	// Connection is disconnected, needs_location, connected or reconnect.
	Connection  string `json:"connection,omitempty"`
	ConnectPath string `json:"connect_path"`
	// Linked: a location is connected (kept for the pages that read it).
	Linked    bool   `json:"linked"`
	AccountID string `json:"account_id,omitempty"`
}

// readProfile reads the connection once. gbp_not_approved is shown as waiting for Google and
// never retried.
func readProfile(ctx context.Context, c GBP, tid uuid.UUID) (ProfileStatus, gbp.Status) {
	if c == nil {
		return ProfileStatus{State: ProfileUnavailable, ConnectPath: ConnectPath, Message: "The Business Profile connection is not set up on this server."}, gbp.Status{}
	}
	st, err := c.Status(ctx, tid.String())
	ps := ProfileStatus{ConnectPath: ConnectPath, Connection: st.Status}
	switch {
	case gbp.NotApproved(err):
		ps.State, ps.Message = ProfileWaitingGoogle, "Waiting for Google access. Google is reviewing our Business Profile API request; nothing to do on your side."
	case err == nil && st.Status == gbp.StateNeedsLocation:
		ps.State, ps.Message = ProfileNotConnected, "Google is connected. Pick the location MarketFlow should look after."
	case err == nil && st.Status == gbp.StateReconnect:
		ps.State, ps.Message = ProfileNotConnected, "Google access ended. Connect your Business Profile again."
	case gbp.NotConnected(err), err == nil && !st.Connected:
		ps.State, ps.Message = ProfileNotConnected, "Connect your Google Business Profile here or in Settings, Integrations, then pick your location."
	case err != nil:
		ps.State, ps.Message = ProfileUnavailable, "The Business Profile could not be read just now. It is checked again on your next visit."
	default:
		ps.State, ps.Message, ps.LocationName, ps.ReviewURL = ProfileConnected, "Connected to "+st.LocationName+".", st.LocationName, st.ReviewURL
		ps.Linked = true
	}
	return ps, st
}

// linkedProfile is the tenant's active connection row with a token, nil when it has none.
func linkedProfile(ctx context.Context, db *ent.Client, tid uuid.UUID) (*ent.ConnectedAccount, error) {
	a, err := db.ConnectedAccount.Query().Where(connectedaccount.TenantIDEQ(tid),
		connectedaccount.AccountTypeEQ(AccountBusinessProfile), connectedaccount.StatusEQ("active"),
		connectedaccount.RefreshCiphertextNEQ("")).
		Order(ent.Desc(connectedaccount.FieldUpdatedAt)).First(ctx)
	if ent.IsNotFound(err) {
		return nil, nil
	}
	return a, err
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
