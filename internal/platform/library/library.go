// Package library keeps a tenant's kept files within its plan (owner, 2026-12-01, plan section M3,
// "Graduated"): kept files are Brand images plus approved Studio videos and posters. The plan's
// tier_limits carry max_library_files, max_library_mb and uploads_daily (subscriptions-api cmd/seed
// plans_marketflow.go, read through Entitlements.Limits); -1 or a missing key is no limit. A
// platform-wide daily cap on files written to object storage (service_config
// storage.daily_write_cap, platform row) is the backstop for every tenant. The demo and platform
// owner bypass has no plan limits. A plan that cannot be read just now does not stop an upload:
// the platform cap still holds.
package library

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"entgo.io/ent/dialect/sql"
	"entgo.io/ent/dialect/sql/sqljson"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/creativeasset"
	"github.com/bengobox/marketflow-api/internal/ent/creativeversion"
	"github.com/bengobox/marketflow-api/internal/platform/subscriptions"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
)

// Limit keys in the plan's tier_limits.
const (
	LimitFiles   = "max_library_files"
	LimitMB      = "max_library_mb"
	LimitUploads = "uploads_daily"
)

// KeyDailyWriteCap is the platform-wide cap on files written to storage a UTC day (default 20000;
// 0 or "off" turns the cap off).
const KeyDailyWriteCap = "storage.daily_write_cap"

const defaultDailyWriteCap = 20000

// ladder is the plan that keeps more, per limit, for the upgrade hint (same numbers as the plan seed).
var ladder = []struct {
	Plan               string
	Files, MB, Uploads int
}{
	{"MarketFlow Starter", 50, 500, 20},
	{"MarketFlow Lite", 150, 2048, 50},
	{"MarketFlow Growth", 400, 5120, 100},
	{"MarketFlow Pro", 1000, 15360, 250},
	{"MarketFlow Business", 3000, 51200, 600},
}

// LimitError is a kept-file limit the plan has reached (409 limit_reached).
type LimitError struct {
	Limit    string `json:"limit"`
	Max      int64  `json:"max"`
	Used     int64  `json:"used"`
	PlanHint string `json:"plan_hint,omitempty"`
	msg      string
}

func (e *LimitError) Error() string { return e.msg }

// Details is the error's details object for the API answer.
func (e *LimitError) Details() map[string]any {
	return map[string]any{"limit": e.Limit, "max": e.Max, "used": e.Used, "plan_hint": e.PlanHint}
}

// ErrPlatformCap is the platform-wide daily storage cap (503, try tomorrow).
var ErrPlatformCap = errors.New("MarketFlow has reached today's storage limit for new files; try again tomorrow")

// Usage is what a tenant keeps and has uploaded today, with its plan's limits (-1: no limit).
type Usage struct {
	Files        Meter  `json:"files"`
	Megabytes    Meter  `json:"megabytes"`
	UploadsToday Meter  `json:"uploads_today"`
	Plan         string `json:"plan,omitempty"`
	UpgradeHint  string `json:"upgrade_hint,omitempty"`
	bytes        int64
}

// Meter is one figure and its limit.
type Meter struct {
	Used  int64 `json:"used"`
	Limit int64 `json:"limit"`
}

// Guard reads usage and checks additions against the plan.
type Guard struct {
	DB *ent.Client
	// Ents is the tenant's cached plan; nil means no plan limits (tests, no subscriptions).
	Ents func(ctx context.Context, tenantID string) *subscriptions.Entitlements
	// Incr counts a file written today across the platform and returns the new count (a shared
	// counter); nil turns the platform cap off.
	Incr func(ctx context.Context, key string, ttl time.Duration) (int64, error)
	// BrandImages reads the tenant's brand images (count, bytes, uploaded today).
	BrandImages func(meta map[string]any, tenantID uuid.UUID, day string) (files int, bytes int64, today int)
	Now         func() time.Time
}

func (g *Guard) now() time.Time {
	if g.Now != nil {
		return g.Now()
	}
	return time.Now()
}

// limits reads the plan's three limits (-1: none) and its name.
func (g *Guard) limits(ctx context.Context, tid uuid.UUID) (files, mb, uploads int64, plan string) {
	files, mb, uploads = -1, -1, -1
	if g == nil || g.Ents == nil {
		return
	}
	e := g.Ents(ctx, tid.String())
	if e == nil || e.Bypass() {
		return
	}
	read := func(k string) int64 {
		if n, ok := e.Limits[k]; ok && n > 0 {
			return int64(n)
		}
		return -1
	}
	files, mb, uploads = read(LimitFiles), read(LimitMB), read(LimitUploads)
	for _, l := range ladder {
		if int64(l.Files) == files {
			plan = l.Plan
		}
	}
	return
}

// LimitMB is the plan's max_library_mb (-1: no limit, also for the bypass and an unread plan).
func (g *Guard) LimitMB(ctx context.Context, tid uuid.UUID) int64 {
	_, mb, _, _ := g.limits(ctx, tid)
	return mb
}

// ClipUses are the uses of an uploaded video that make it a short clip kept as a generation input
// (a scene or a remix reference; creative clip uploads). Such a clip counts toward the space
// from the moment it is ready, not only once approved.
var ClipUses = []string{"scene", "remix"}

// UsageOf is the tenant's kept files, space and uploads today against its plan.
func (g *Guard) UsageOf(ctx context.Context, tid uuid.UUID) (Usage, error) {
	var u Usage
	t, err := g.DB.Tenant.Get(ctx, tid)
	if err != nil {
		return u, err
	}
	day := g.now().UTC().Format("2006-01-02")
	if g.BrandImages != nil {
		f, b, today := g.BrandImages(t.Metadata, tid, day)
		u.Files.Used, u.bytes, u.UploadsToday.Used = int64(f), b, int64(today)
	}
	var agg []struct {
		Count int64  `json:"count"`
		Sum   *int64 `json:"sum"` // NULL without files
	}
	err = g.DB.CreativeAsset.Query().
		Where(creativeasset.TenantIDEQ(tid), creativeasset.PurgedAtIsNil(), creativeasset.KindIn("image", "video"),
			creativeasset.HasVersionWith(creativeversion.StatusEQ("approved"))).
		Aggregate(ent.Count(), ent.Sum(creativeasset.FieldBytes)).Scan(ctx, &agg)
	if err != nil {
		return u, err
	}
	if len(agg) > 0 {
		u.Files.Used += agg[0].Count
		if agg[0].Sum != nil {
			u.bytes += *agg[0].Sum
		}
	}
	// Short clips uploaded from a device for a scene or a remix count once ready (approved ones
	// are counted above).
	var clips []struct {
		Count int64  `json:"count"`
		Sum   *int64 `json:"sum"`
	}
	err = g.DB.CreativeAsset.Query().
		Where(creativeasset.TenantIDEQ(tid), creativeasset.PurgedAtIsNil(), creativeasset.KindEQ("video"),
			creativeasset.HasVersionWith(creativeversion.StatusEQ("ready"), func(s *sql.Selector) {
				s.Where(sqljson.ValueEQ(creativeversion.FieldMetadata, "upload", sqljson.Path("source")))
				s.Where(sqljson.ValueIn(creativeversion.FieldMetadata, []any{ClipUses[0], ClipUses[1]}, sqljson.Path("use")))
			})).
		Aggregate(ent.Count(), ent.Sum(creativeasset.FieldBytes)).Scan(ctx, &clips)
	if err != nil {
		return u, err
	}
	if len(clips) > 0 {
		u.Files.Used += clips[0].Count
		if clips[0].Sum != nil {
			u.bytes += *clips[0].Sum
		}
	}
	u.Megabytes.Used = (u.bytes + (1<<20 - 1)) >> 20
	u.Files.Limit, u.Megabytes.Limit, u.UploadsToday.Limit, u.Plan = g.limits(ctx, tid)
	u.UpgradeHint = hint(u.Files.Limit)
	return u, nil
}

// hint names the next plan up and what it keeps.
func hint(files int64) string {
	for i, l := range ladder {
		if int64(l.Files) == files && i+1 < len(ladder) {
			n := ladder[i+1]
			return fmt.Sprintf("%s keeps %d files and %s", n.Plan, n.Files, sizeWords(n.MB))
		}
	}
	return ""
}

func sizeWords(mb int) string {
	if mb >= 1024 && mb%1024 == 0 {
		return strconv.Itoa(mb/1024) + " GB"
	}
	return strconv.Itoa(mb) + " MB"
}

// Check refuses adding files (bytes in all) when a plan limit would be passed; upload says the files
// are new uploads that count toward the day's uploads (an approval of a Studio video is not).
// It does not count the files; Wrote does, once they are stored.
func (g *Guard) Check(ctx context.Context, tid uuid.UUID, files int, bytes int64, upload bool) error {
	if g == nil || g.DB == nil {
		return nil
	}
	maxFiles, maxMB, maxUploads, _ := g.limits(ctx, tid)
	if maxFiles < 0 && maxMB < 0 && maxUploads < 0 {
		return nil
	}
	u, err := g.UsageOf(ctx, tid)
	if err != nil {
		return nil // usage unread: the platform cap still holds
	}
	h := hint(maxFiles)
	switch {
	case maxFiles >= 0 && u.Files.Used+int64(files) > maxFiles:
		return &LimitError{Limit: LimitFiles, Max: maxFiles, Used: u.Files.Used, PlanHint: h,
			msg: fmt.Sprintf("you keep %d of the %d files your plan allows; delete some or upgrade", u.Files.Used, maxFiles)}
	case maxMB >= 0 && u.bytes+bytes > maxMB<<20:
		return &LimitError{Limit: LimitMB, Max: maxMB, Used: u.Megabytes.Used, PlanHint: h,
			msg: fmt.Sprintf("your files take %d MB of the %s your plan allows; delete some or upgrade", u.Megabytes.Used, sizeWords(int(maxMB)))}
	case upload && maxUploads >= 0 && u.UploadsToday.Used+int64(files) > maxUploads:
		return &LimitError{Limit: LimitUploads, Max: maxUploads, Used: u.UploadsToday.Used, PlanHint: h,
			msg: fmt.Sprintf("you added %d files today, the most your plan allows a day; try again tomorrow or upgrade", u.UploadsToday.Used)}
	}
	return nil
}

// Reserve takes n files of the platform's daily write cap before they are stored; ErrPlatformCap
// once the day's cap is reached. A counter that cannot be read lets the write through.
func (g *Guard) Reserve(ctx context.Context, n int) error {
	if g == nil || g.Incr == nil || n <= 0 || g.DB == nil {
		return nil
	}
	limit := int64(defaultDailyWriteCap)
	switch v := strings.ToLower(strings.TrimSpace(svcconfig.Value(ctx, g.DB, uuid.Nil, KeyDailyWriteCap))); v {
	case "":
	case "off", "0":
		return nil
	default:
		if x, err := strconv.ParseInt(v, 10, 64); err == nil && x > 0 {
			limit = x
		}
	}
	key := "marketflow:storage-writes:" + g.now().UTC().Format("2006-01-02")
	var total int64
	for i := 0; i < n; i++ {
		c, err := g.Incr(ctx, key, 26*time.Hour)
		if err != nil {
			return nil
		}
		total = c
	}
	if total > limit {
		return ErrPlatformCap
	}
	return nil
}

// EntsOf reads a tenant's cached plan from the subscriptions client (nil client: no plan limits).
func EntsOf(c *subscriptions.Client) func(ctx context.Context, tenantID string) *subscriptions.Entitlements {
	if c == nil {
		return nil
	}
	return func(ctx context.Context, tid string) *subscriptions.Entitlements {
		e, _ := c.Snapshot(ctx, tid, false)
		return e
	}
}

// RedisIncr counts in a shared Redis key that expires ttl after its first count (nil: no cap).
func RedisIncr(rdb redis.UniversalClient) func(ctx context.Context, key string, ttl time.Duration) (int64, error) {
	if rdb == nil {
		return nil
	}
	return func(ctx context.Context, key string, ttl time.Duration) (int64, error) {
		n, err := rdb.Incr(ctx, key).Result()
		if err == nil && n == 1 {
			rdb.Expire(ctx, key, ttl)
		}
		return n, err
	}
}
