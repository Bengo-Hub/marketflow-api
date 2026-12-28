// Package svcconfig reads typed values from the service_config table, where a tenant's row
// overrides the platform's (tenant_id NULL) row. Settings that people change belong here or in
// provider settings, never in code (owner rule 2026-11-20); code keeps only documented fallbacks.
package svcconfig

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/serviceconfig"
)

// Value returns the tenant's value for key, else the platform's, else "" (tenant uuid.Nil reads
// the platform row only).
func Value(ctx context.Context, db *ent.Client, tenantID uuid.UUID, key string) string {
	q := db.ServiceConfig.Query().Where(serviceconfig.ConfigKey(key))
	if tenantID == uuid.Nil {
		q = q.Where(serviceconfig.TenantIDIsNil())
	} else {
		q = q.Where(serviceconfig.Or(serviceconfig.TenantID(tenantID), serviceconfig.TenantIDIsNil()))
	}
	rows, err := q.Limit(2).All(ctx)
	if err != nil {
		return ""
	}
	platform := ""
	for _, r := range rows {
		if r.TenantID != nil && *r.TenantID == tenantID {
			return strings.TrimSpace(r.ConfigValue)
		}
		if r.TenantID == nil {
			platform = strings.TrimSpace(r.ConfigValue)
		}
	}
	return platform
}

// Int is Value as a whole number within [min, max], or fallback when it is unset, unreadable or
// outside them.
func Int(ctx context.Context, db *ent.Client, tenantID uuid.UUID, key string, fallback, min, max int) int {
	if n, err := strconv.Atoi(Value(ctx, db, tenantID, key)); err == nil && n >= min && n <= max {
		return n
	}
	return fallback
}

// TenantValue is the tenant's own value for key, "" when it has none (the platform row is not read),
// so a caller can tell an inherited setting from a customised one.
func TenantValue(ctx context.Context, db *ent.Client, tenantID uuid.UUID, key string) string {
	if tenantID == uuid.Nil {
		return ""
	}
	row, err := db.ServiceConfig.Query().Where(serviceconfig.ConfigKey(key), serviceconfig.TenantID(tenantID)).First(ctx)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(row.ConfigValue)
}

// ParseDuration reads a Go duration ("24h") or a plain number of hours ("72"); ok is false for an
// empty or unreadable value or one outside [min, max] (a zero bound is not checked).
func ParseDuration(v string, min, max time.Duration) (time.Duration, bool) {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0, false
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		h, herr := strconv.ParseFloat(v, 64)
		if herr != nil {
			return 0, false
		}
		d = time.Duration(h * float64(time.Hour))
	}
	if (min > 0 && d < min) || (max > 0 && d > max) {
		return 0, false
	}
	return d, true
}

// Duration is the tenant's (else the platform's) duration for key within [min, max], or fallback.
// Unlike Value it treats an invalid tenant value as unset and falls through to the platform's.
func Duration(ctx context.Context, db *ent.Client, tenantID uuid.UUID, key string, fallback, min, max time.Duration) time.Duration {
	q := db.ServiceConfig.Query().Where(serviceconfig.ConfigKey(key))
	if tenantID == uuid.Nil {
		q = q.Where(serviceconfig.TenantIDIsNil())
	} else {
		q = q.Where(serviceconfig.Or(serviceconfig.TenantID(tenantID), serviceconfig.TenantIDIsNil()))
	}
	rows, err := q.Limit(2).All(ctx)
	if err != nil {
		return fallback
	}
	var tenant, platform time.Duration
	for _, r := range rows {
		d, ok := ParseDuration(r.ConfigValue, min, max)
		if !ok {
			continue
		}
		if r.TenantID != nil && *r.TenantID == tenantID {
			tenant = d
		} else if r.TenantID == nil {
			platform = d
		}
	}
	switch {
	case tenant > 0:
		return tenant
	case platform > 0:
		return platform
	}
	return fallback
}

// Object is the platform's JSON object for key with the tenant's object laid over it field by
// field (tenant uuid.Nil reads the platform's only), or nil when neither is set. A value that is
// not a JSON object is treated as unset.
func Object(ctx context.Context, db *ent.Client, tenantID uuid.UUID, key string) map[string]any {
	q := db.ServiceConfig.Query().Where(serviceconfig.ConfigKey(key))
	if tenantID == uuid.Nil {
		q = q.Where(serviceconfig.TenantIDIsNil())
	} else {
		q = q.Where(serviceconfig.Or(serviceconfig.TenantID(tenantID), serviceconfig.TenantIDIsNil()))
	}
	rows, err := q.Limit(2).All(ctx)
	if err != nil {
		return nil
	}
	var platform, tenant map[string]any
	for _, r := range rows {
		var m map[string]any
		if json.Unmarshal([]byte(strings.TrimSpace(r.ConfigValue)), &m) != nil || len(m) == 0 {
			continue
		}
		if r.TenantID == nil {
			platform = m
		} else if *r.TenantID == tenantID {
			tenant = m
		}
	}
	if platform == nil && tenant == nil {
		return nil
	}
	out := map[string]any{}
	for k, v := range platform {
		out[k] = v
	}
	for k, v := range tenant {
		out[k] = v
	}
	return out
}

// MediaEncodeKey is how finished videos are encoded (marketflow-ai media/encodeprofile.go): a
// JSON object with any of preset, crf, maxrate_kbps (at 1080p), audio_kbps, gop_seconds and
// scene_crf. Tenant fields over the platform's; marketflow-ai keeps its measured default for a
// missing or out-of-range field.
const MediaEncodeKey = "media.encode"

// MediaEncode is the encode profile sent with every render, motion poster and reframe, or nil.
func MediaEncode(ctx context.Context, db *ent.Client, tenantID uuid.UUID) map[string]any {
	return Object(ctx, db, tenantID, MediaEncodeKey)
}

// MediaSafeZoneKey is the share of a vertical video ad kept clear of words (marketflow-ai
// media/safe_zone.go): a JSON object with any of top, bottom and side as fractions of the frame.
// Tenant fields over the platform's; marketflow-ai keeps Meta's Reels safe zone (top 0.14,
// bottom 0.35, side 0.06) for a missing or out-of-range field (owner, 2026-12-08).
const MediaSafeZoneKey = "media.safe_zone"

// MediaSafeZone is the safe zone sent with every video ad render, or nil.
func MediaSafeZone(ctx context.Context, db *ent.Client, tenantID uuid.UUID) map[string]any {
	return Object(ctx, db, tenantID, MediaSafeZoneKey)
}

// SetTenant writes the tenant's own row for key (the platform row stays the default); a second
// writer racing on the unique row updates it instead. description says where it was set.
// VeraVoiceKey is how Vera talks in chats (marketflow-ai rag/voice.go): a JSON object with humour
// ("light" or "off") and mirror_language (true: answer in the guest's own mix of English and
// Swahili or Sheng). Tenant fields over the platform's. Unset is light humour with mirroring on,
// the owner's default for every business (2026-12-22); a business switches either off in
// Settings > Marketing context.
const VeraVoiceKey = "vera.voice"

// Humour levels of VeraVoice.
const (
	HumourLight = "light"
	HumourOff   = "off"
)

// Voice is Vera's chat voice for one business.
type Voice struct {
	Humour         string `json:"humour"`
	MirrorLanguage bool   `json:"mirror_language"`
}

// DefaultVoice is the voice when no row sets it.
func DefaultVoice() Voice { return Voice{Humour: HumourLight, MirrorLanguage: true} }

// VoiceFrom reads a vera.voice object over the default; unknown humour values are ignored.
func VoiceFrom(m map[string]any) Voice {
	v := DefaultVoice()
	if h, ok := m["humour"].(string); ok && (h == HumourLight || h == HumourOff) {
		v.Humour = h
	}
	if b, ok := m["mirror_language"].(bool); ok {
		v.MirrorLanguage = b
	}
	return v
}

// VeraVoice is the tenant's voice (tenant fields over the platform's over DefaultVoice); tenant
// uuid.Nil reads the platform's.
func VeraVoice(ctx context.Context, db *ent.Client, tenantID uuid.UUID) Voice {
	return VoiceFrom(Object(ctx, db, tenantID, VeraVoiceKey))
}

// ClearTenant deletes the tenant's own row of key, so the tenant inherits the platform's again.
func ClearTenant(ctx context.Context, db *ent.Client, tenantID uuid.UUID, key string) error {
	_, err := db.ServiceConfig.Delete().Where(serviceconfig.ConfigKey(key), serviceconfig.TenantID(tenantID)).Exec(ctx)
	return err
}

// SetPlatform writes the platform row of key (tenant_id NULL), creating it when missing. It is for
// values the service itself records (a backfill version); admins change settings in the UI.
func SetPlatform(ctx context.Context, db *ent.Client, key, value, description string) error {
	n, err := db.ServiceConfig.Update().Where(serviceconfig.ConfigKey(key), serviceconfig.TenantIDIsNil()).SetConfigValue(value).Save(ctx)
	if err != nil || n > 0 {
		return err
	}
	err = db.ServiceConfig.Create().SetConfigKey(key).SetConfigValue(value).SetConfigType("string").SetDescription(description).Exec(ctx)
	if ent.IsConstraintError(err) {
		_, err = db.ServiceConfig.Update().Where(serviceconfig.ConfigKey(key), serviceconfig.TenantIDIsNil()).SetConfigValue(value).Save(ctx)
	}
	return err
}

func SetTenant(ctx context.Context, db *ent.Client, tenantID uuid.UUID, key, value, description string) error {
	n, err := db.ServiceConfig.Update().Where(serviceconfig.ConfigKey(key), serviceconfig.TenantID(tenantID)).SetConfigValue(value).Save(ctx)
	if err != nil || n > 0 {
		return err
	}
	err = db.ServiceConfig.Create().SetTenantID(tenantID).SetConfigKey(key).SetConfigValue(value).SetConfigType("string").
		SetDescription(description).Exec(ctx)
	if ent.IsConstraintError(err) {
		_, err = db.ServiceConfig.Update().Where(serviceconfig.ConfigKey(key), serviceconfig.TenantID(tenantID)).SetConfigValue(value).Save(ctx)
	}
	return err
}
