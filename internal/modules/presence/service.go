package presence

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/connectedaccount"
	"github.com/bengobox/marketflow-api/internal/platform/actionlink"
	"github.com/bengobox/marketflow-api/internal/platform/fieldsuggest"
)

// Service builds the presence profile and keeps the platforms in step with it.
type Service struct {
	DB *ent.Client
	// Identity reads the business's account record (auth-api, through the shared tenant cache).
	Identity func(ctx context.Context, t *ent.Tenant) (Identity, error)
	// Voice is the brand voice from the brand context (marketingos); nil leaves it empty.
	Voice func(ctx context.Context, tid uuid.UUID) string
	// Portal is MarketFlow's public address, where booking, lead and profile pages are served.
	Portal string
	Writer *fieldsuggest.Client
	// Remotes reach each push platform; GBP is the Business Profile one (nil when the gbp client is
	// not configured).
	Remotes map[string]Remote
	GBP     Remote
	// Google is the same Business Profile client for the optimiser, and Offers the brand
	// context's offers it works from (optimise.go).
	Google Profiles
	Offers func(ctx context.Context, tid uuid.UUID) []string
	// Gate reports a plan feature (adtier.Gate.Has: the platform owner and demo bypass).
	Gate  func(ctx context.Context, tid uuid.UUID, feature string) bool
	Sleep sleeper
	Now   func() time.Time
}

// ErrNoIdentity is an account record that could not be read (auth-api down): nothing is compared
// or pushed against a half-empty profile.
var ErrNoIdentity = errors.New("the business's account details cannot be read right now; try again shortly")

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// Profile builds the tenant's presence profile.
func (s *Service) Profile(ctx context.Context, tid uuid.UUID) (*ent.Tenant, Profile, error) {
	t, err := s.DB.Tenant.Get(ctx, tid)
	if err != nil {
		return nil, Profile{}, err
	}
	var id Identity
	if s.Identity != nil {
		if id, err = s.Identity(ctx, t); err != nil {
			return t, Profile{}, ErrNoIdentity
		}
	}
	voice := ""
	if s.Voice != nil {
		voice = s.Voice(ctx, tid)
	}
	c := actionlink.Candidates{Booking: actionlink.BookingURL(s.Portal, t), Website: actionlink.Website(t, id.Website),
		Storefront: id.Storefront, Funnel: actionlink.NewestFunnel(ctx, s.DB, t, s.Portal), Profile: actionlink.ProfileURL(s.Portal, t)}
	return t, Build(t, id, voice, c, ReadBios(t)), nil
}

// accountPlatforms maps the connected account types to presence platforms.
var accountPlatforms = map[string]string{"facebook_page": Facebook, "youtube_channel": YouTube,
	"instagram_business": Instagram, "tiktok_creator": TikTok}

// Targets lists where the business appears: its active connected accounts and, when the gbp client is
// configured, its Business Profile.
func (s *Service) Targets(ctx context.Context, tid uuid.UUID) ([]Target, error) {
	types := make([]string, 0, len(accountPlatforms))
	for t := range accountPlatforms {
		types = append(types, t)
	}
	rows, err := s.DB.ConnectedAccount.Query().Where(connectedaccount.TenantIDEQ(tid), connectedaccount.StatusEQ("active"),
		connectedaccount.AccountTypeIn(types...)).Order(ent.Asc(connectedaccount.FieldAccountType), ent.Asc(connectedaccount.FieldDisplayName)).
		Limit(20).All(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]Target, 0, len(rows)+1)
	for _, a := range rows {
		p := accountPlatforms[a.AccountType]
		check, edit := checkLinks(p, a.ExternalID, a.DisplayName, a.Metadata)
		out = append(out, Target{Key: a.AccountType + ":" + a.ExternalID, Platform: p, Name: a.DisplayName,
			ExternalID: a.ExternalID, CheckURL: check, EditURL: edit, Account: a})
	}
	if s.GBP != nil {
		_, edit := checkLinks(BusinessProfile, "", "", nil)
		out = append(out, Target{Key: BusinessProfile, Platform: BusinessProfile, Name: "Google Business Profile", EditURL: edit})
	}
	return out, nil
}

// remote is the platform's Remote; nil for a guide platform.
func (s *Service) remote(platform string) Remote {
	if platform == BusinessProfile {
		return s.GBP
	}
	return s.Remotes[platform]
}

// Diff is one field that differs.
type Diff struct {
	Field  string `json:"field"`
	Ours   string `json:"ours"`
	Theirs string `json:"theirs"`
	// ChangedThere: the platform showed our value before and now shows another, so someone edited
	// it there (Google also edits Business Profiles itself).
	ChangedThere bool `json:"changed_there,omitempty"`
}

// Differences lists the fields where the platform shows something other than the profile. A
// field the profile has no value for is never a difference.
func Differences(want Desired, have map[string]string) []Diff {
	out := []Diff{}
	for _, k := range sortedKeys(want.Values) {
		if v := want.Values[k]; !Same(k, v, have[k]) {
			out = append(out, Diff{Field: k, Ours: want.Raw[k], Theirs: have[k]})
		}
	}
	return out
}
