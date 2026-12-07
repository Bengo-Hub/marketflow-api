// Package googlefirst is Google-first mode (growth plan Phase 1, owner 2026-12-06 and
// 2026-12-07): Google Performance Max gets what the business already has (texts, Brand images
// and website pictures, the logo, the YouTube channel's videos, search themes and audience
// signals) and Google makes the rest, with no AI credits spent on ad assets and no Studio video
// needed. Both switches are service config, the platform row first and the tenant's row over it.
package googlefirst

import (
	"context"
	"strings"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/modules/brandimages"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
)

// Service config keys.
const (
	// Key switches Google-first mode: "on" or "off" (default off).
	Key = "ads.google.first"
	// KeyAllPictures: in Google-first mode, "on" (default) sends every Brand images and website
	// picture, people in them included (owner, 2026-12-07); "off" leaves out the pictures of a
	// person and keeps pictures the owner's choice in the setup assistant.
	KeyAllPictures = "ads.google.first_all_pictures"
)

// MaxPictures is Google's limit of pictures of one shape in an asset group.
const MaxPictures = 20

// On reports whether the business runs in Google-first mode.
func On(ctx context.Context, db *ent.Client, tenantID uuid.UUID) bool {
	return switchOn(svcconfig.Value(ctx, db, tenantID, Key), false)
}

// AllPictures reports whether Google-first mode sends every picture, people included. It is
// false when Google-first mode is off.
func AllPictures(ctx context.Context, db *ent.Client, tenantID uuid.UUID) bool {
	return On(ctx, db, tenantID) && switchOn(svcconfig.Value(ctx, db, tenantID, KeyAllPictures), true)
}

// switchOn reads an on/off value; anything else is the default.
func switchOn(v string, def bool) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "on", "true", "yes", "1":
		return true
	case "off", "false", "no", "0":
		return false
	}
	return def
}

// PictureKeys are the Brand images photos (website imports included) Google-first mode sends, at
// most MaxPictures. people false leaves out the pictures of a person with a consent record.
func PictureKeys(meta map[string]any, tenantID uuid.UUID, people bool) []string {
	faces := brandimages.FaceImages(meta)
	var out []string
	for _, img := range brandimages.OfKind(meta, tenantID, brandimages.KindPhoto) {
		if len(out) == MaxPictures {
			break
		}
		if !people && faces[img.ID] {
			continue
		}
		out = append(out, img.Key)
	}
	return out
}
