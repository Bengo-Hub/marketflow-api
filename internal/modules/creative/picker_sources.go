package creative

import (
	sharedcache "github.com/Bengo-Hub/cache"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
)

// PickerSources are what the Studio's picture picker reads. The API (the Studio, WhatsApp, agent
// proposals) and the worker (the autopilot) both build the picker with NewPicker from the same
// sources, so a video made anywhere starts from the same ranking and preselection.
type PickerSources struct {
	DB *ent.Client
	// Pictures reads web pages and the stored brand pictures (brandimages.Service, with its shared
	// and inherited files).
	Pictures PictureReader
	// Links signs brand picture keys (brandimages.Linker.Links at the list TTL).
	Links func(uuid.UUID, []string) []string
	// Cache keeps the slow page reads per brief; nil reads every time.
	Cache *sharedcache.Aside
	// Offerings finds an offering again for its photos and page; nil skips it.
	Offerings *Offerings
	// Social reads the connected Facebook Page and Instagram pictures with tokens SocialKeys opens;
	// either nil skips them.
	Social     SocialReader
	SocialKeys Decrypter
	Logger     *zap.Logger
}

// NewPicker builds the Studio's picture picker from its sources. Making pictures with AI
// (WithAIPictures) is added by the API only: the worker never makes paid pictures for a pick.
func NewPicker(s PickerSources) *AssetFinder {
	logger := s.Logger
	if logger == nil {
		logger = zap.NewNop()
	}
	f := NewAssetFinder(s.DB, s.Pictures, s.Links, s.Cache, logger)
	if s.Offerings != nil {
		f = f.WithOfferings(s.Offerings)
	}
	if s.Social != nil && s.SocialKeys != nil {
		f = f.WithSocial(s.Social, s.SocialKeys)
	}
	return f
}
