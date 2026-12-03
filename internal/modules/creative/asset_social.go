package creative

import (
	"context"
	"slices"
	"strings"
	"time"

	sharedcache "github.com/Bengo-Hub/cache"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/connectedaccount"
	"github.com/bengobox/marketflow-api/internal/integrations/meta"
)

// The business's own recent pictures on the Facebook Page and Instagram account it connected
// (plan item 35): candidates in the picture picker, ranked by fit on their captions like a website
// picture. Only reads, with the tokens the tenant already connected; a business that connected
// neither is skipped silently. TikTok is not read: the connected TikTok scopes (user.info.basic,
// video.publish, video.upload) do not include video.list, so cover images cannot be listed without
// asking every creator to connect again. Google Business Profile has no integration yet.

// AssetFromSocial is a picture the business posted on its own Facebook Page or Instagram account.
const AssetFromSocial = "social"

// The tile labels of social pictures.
const (
	socialFacebookLabel  = "Your Facebook"
	socialInstagramLabel = "Your Instagram"
)

// Scopes a connected account must hold for its pictures to be read. An account whose scopes were
// not recorded is tried; Meta's refusal then skips it.
var (
	facebookReadScopes  = []string{"pages_read_engagement"}
	instagramReadScopes = []string{"instagram_basic"}
)

// SocialReader lists a Page's and an Instagram account's recent pictures (meta.Client).
type SocialReader interface {
	PagePhotos(ctx context.Context, pageToken, pageID string, limit int) ([]meta.SocialPicture, error)
	InstagramMedia(ctx context.Context, token, igUserID string, limit int) ([]meta.SocialPicture, error)
}

// Decrypter opens a connected account's stored token (encryption.KeyProvider).
type Decrypter interface {
	Decrypt(ctx context.Context, ciphertext string) (string, error)
}

// WithSocial lets the finder read the connected Facebook Page's and Instagram account's pictures.
func (f *AssetFinder) WithSocial(r SocialReader, keys Decrypter) *AssetFinder {
	f.social, f.socialKeys = r, keys
	return f
}

// socialPic is one cached social picture.
type socialPic struct {
	URL      string `json:"url"`
	Caption  string `json:"caption,omitempty"`
	Platform string `json:"platform"` // "facebook" | "instagram"
}

// socialReads is what is cached per tenant.
type socialReads struct {
	Pictures []socialPic `json:"pictures"`
	Failed   bool        `json:"failed,omitempty"`
}

func socialCacheKey(tenantID uuid.UUID) string {
	return sharedcache.Key("marketflow", "social-pictures", tenantID.String())
}

// socialPictures returns the tenant's recent social pictures, cached per tenant (an hour by
// default; the retry wait after a failure).
func (f *AssetFinder) socialPictures(ctx context.Context, t *ent.Tenant, rules assetRules) []socialPic {
	if f.social == nil || f.socialKeys == nil || t == nil || rules.Social < 1 {
		return nil
	}
	reads, err := sharedcache.GetOrSetTTL(ctx, f.cache, socialCacheKey(t.ID),
		func(ctx context.Context) (socialReads, time.Duration, error) {
			r := f.readSocial(ctx, t, rules)
			if r.Failed {
				return r, rules.RetryFor, nil
			}
			return r, rules.SocialFor, nil
		})
	if err != nil {
		return nil
	}
	return reads.Pictures
}

// socialAccount is a connected account to read and its token.
type socialAccount struct {
	externalID, token string
}

// pickSocialAccount chooses, of the tenant's active accounts of one type, the one tied to the
// default Page (tenants.meta_page_id), else the first; nil when none may be read.
func (f *AssetFinder) pickSocialAccount(ctx context.Context, rows []*ent.ConnectedAccount, kind, defaultPage string, scopes []string) *socialAccount {
	var best *ent.ConnectedAccount
	for _, a := range rows {
		if a.AccountType != kind || a.TokenCiphertext == "" || !hasScopes(a.Scopes, scopes) {
			continue
		}
		page := a.ExternalID
		if kind == "instagram_business" {
			page = str(a.Metadata["page_id"])
		}
		if best == nil || (defaultPage != "" && page == defaultPage) {
			best = a
		}
	}
	if best == nil {
		return nil
	}
	tok, err := f.socialKeys.Decrypt(ctx, best.TokenCiphertext)
	if err != nil || tok == "" {
		return nil
	}
	return &socialAccount{externalID: best.ExternalID, token: tok}
}

// hasScopes is true when every wanted scope was granted, or when none were recorded.
func hasScopes(granted, want []string) bool {
	if len(granted) == 0 {
		return true
	}
	for _, w := range want {
		if !slices.Contains(granted, w) {
			return false
		}
	}
	return true
}

// readSocial reads both platforms within the reading budget and interleaves them, newest first,
// up to rules.Social pictures.
func (f *AssetFinder) readSocial(ctx context.Context, t *ent.Tenant, rules assetRules) socialReads {
	var out socialReads
	rows, err := f.db.ConnectedAccount.Query().
		Where(connectedaccount.TenantID(t.ID), connectedaccount.StatusEQ("active"),
			connectedaccount.AccountTypeIn("facebook_page", "instagram_business")).
		All(ctx)
	if err != nil || len(rows) == 0 {
		return out
	}
	defaultPage := ""
	if t.MetaPageID != nil {
		defaultPage = *t.MetaPageID
	}
	ctx, cancel := context.WithTimeout(ctx, rules.Read)
	defer cancel()
	var fb, ig []meta.SocialPicture
	if a := f.pickSocialAccount(ctx, rows, "facebook_page", defaultPage, facebookReadScopes); a != nil {
		if fb, err = f.social.PagePhotos(ctx, a.token, a.externalID, rules.Social); err != nil {
			out.Failed = true
			f.logger.Info("facebook page photos not read", zap.String("tenant", t.ID.String()), zap.Error(err))
		}
	}
	if a := f.pickSocialAccount(ctx, rows, "instagram_business", defaultPage, instagramReadScopes); a != nil {
		if ig, err = f.social.InstagramMedia(ctx, a.token, a.externalID, rules.Social); err != nil {
			out.Failed = true
			f.logger.Info("instagram media not read", zap.String("tenant", t.ID.String()), zap.Error(err))
		}
	}
	for i := 0; len(out.Pictures) < rules.Social && (i < len(fb) || i < len(ig)); i++ {
		if i < len(fb) && httpURL(fb[i].URL) {
			out.Pictures = append(out.Pictures, socialPic{URL: fb[i].URL, Caption: fb[i].Caption, Platform: "facebook"})
		}
		if i < len(ig) && httpURL(ig[i].URL) && len(out.Pictures) < rules.Social {
			out.Pictures = append(out.Pictures, socialPic{URL: ig[i].URL, Caption: ig[i].Caption, Platform: "instagram"})
		}
	}
	return out
}

// socialCandidate is a social picture as a picker candidate, judged on its caption.
func socialCandidate(p socialPic) AssetCandidate {
	label := socialFacebookLabel
	if p.Platform == "instagram" {
		label = socialInstagramLabel
	}
	return AssetCandidate{URL: p.URL, Source: AssetFromSocial, From: label, text: strings.TrimSpace(p.Caption)}
}
