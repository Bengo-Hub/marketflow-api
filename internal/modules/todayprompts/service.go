// Package todayprompts is "Made for you today" (plan items 55 and 56, owner 2026-12-04): a few
// ready-to-send requests for a video ad or a poster, written each day for each business by the
// Marketing Manager with the Research Analyst and the Strategist (marketflow-ai
// POST /api/v1/internal/os/today-prompts), from its brand context, knowledge base, market
// research, best sellers and the season. The owner taps one on the team chat, the Studio or the
// chat page and the box fills in; an autopilot agent can take them as its input.
//
// Cost and load: one generation per business per day (at most regen_max when its brand context,
// research or catalogue changes), cached in Redis until the next day. Forever distributors share
// one set a day written at platform scope; each distributor's copy only fills in its own name, so
// no model call is made per distributor. Paying plans (3 ideas and up) are written ahead by the
// daily job at the configured time; a free plan's single idea is written on demand, when the
// owner first opens a chat that day. Until a set is written, the seeded ideas show.
package todayprompts

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	sharedcache "github.com/Bengo-Hub/cache"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	enttenant "github.com/bengobox/marketflow-api/internal/ent/tenant"
	"github.com/bengobox/marketflow-api/internal/modules/creative"
	"github.com/bengobox/marketflow-api/internal/modules/marketingos"
	"github.com/bengobox/marketflow-api/internal/platform/shareddefaults"
	"github.com/bengobox/marketflow-api/internal/platform/subscriptions"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
)

// Prompt is one idea: Title on the pill, Prompt filled into the box.
type Prompt struct {
	Title    string `json:"title"`
	Format   string `json:"format"` // video | poster | story
	Offering string `json:"offering"`
	Angle    string `json:"angle,omitempty"`
	Audience string `json:"audience,omitempty"`
	WhyToday string `json:"why_today,omitempty"`
	Prompt   string `json:"prompt"`
	// Play is the research play the idea follows (marketingos/plays.go), "" for none.
	Play string `json:"play,omitempty"`
	// Story is a story idea's whole Story series form (Format "story"); nil for the others.
	Story *StoryIdea `json:"story,omitempty"`
	// Months limits a seed to its season (1-12); empty is any month. Generated ideas have none.
	Months []int `json:"months,omitempty"`
}

// FormatStory is a story idea (owner, 2026-12-05, plan feature marketflow_story_ideas, Growth and
// up): a short title that fills the whole Story series form in the Studio.
const FormatStory = "story"

// StoryIdea is what a story idea fills in (creative.StorySeriesInput's bible, beats and call to
// action); the offering is the Prompt's Offering.
type StoryIdea struct {
	Premise  string               `json:"premise"`
	Genre    string               `json:"genre"`
	Cast     []creative.StoryCast `json:"cast"`
	Episodes int                  `json:"episodes"`
	Beats    []string             `json:"beats,omitempty"`
	CTA      string               `json:"cta,omitempty"`
}

// Today is a business's set for one day.
type Today struct {
	Enabled bool   `json:"enabled"`
	Date    string `json:"date"`
	// Source is generated, shared (the Forever set) or seed (written ahead by us, while the day's
	// set is not ready).
	Source      string    `json:"source"`
	Generating  bool      `json:"generating"`
	GeneratedAt time.Time `json:"generated_at,omitzero"`
	Items       []Prompt  `json:"items"`
}

// ConfigKey is the svcconfig object (platform row, a tenant's fields over it):
// {"enabled": true, "time": "05:30", "model_class": "standard", "free_model_class": "nano",
// "regen_max": 2, "count": 0, "story_count": 2}. count > 0 lowers the plan's number (never raises
// it, except for the platform tenant, which is never blocked). story_count is how many story ideas
// a plan with marketflow_story_ideas gets each day on top of the video and poster ideas (0 turns
// them off, at most maxStoryCount); they are written in the same daily generation.
const ConfigKey = "marketing.today_prompts"

// LimitKey is the plan limit subscriptions-api sets: Starter 1, Lite 3, Growth 3, Pro 5, Business 5.
const LimitKey = "today_prompts_daily"

// Config is the read config.
type Config struct {
	Enabled        bool
	Time           time.Duration // local time of day the job writes ahead
	ModelClass     string
	FreeModelClass string
	RegenMax       int
	Count          int
	StoryCount     int
}

// Defaults when svcconfig sets nothing.
const (
	defaultCount      = 3
	maxCount          = 6
	defaultStoryCount = 2
	maxStoryCount     = 3
	sharedCount       = 5
	cacheTTL          = 30 * time.Hour
	genTimeout        = 60 * time.Second
	genLockTTL        = 90 * time.Second
	aiDownBackoff     = 10 * time.Minute
	keyPrefix         = "marketflow:today-prompts:"
)

// ReadConfig reads the tenant's config with the documented fallbacks.
func ReadConfig(obj map[string]any) Config {
	c := Config{Enabled: true, Time: 5*time.Hour + 30*time.Minute, ModelClass: "standard", FreeModelClass: "nano", RegenMax: 2, StoryCount: defaultStoryCount}
	if v, ok := obj["enabled"].(bool); ok {
		c.Enabled = v
	}
	if s, ok := obj["time"].(string); ok {
		if t, err := time.Parse("15:04", strings.TrimSpace(s)); err == nil {
			c.Time = time.Duration(t.Hour())*time.Hour + time.Duration(t.Minute())*time.Minute
		}
	}
	for key, dst := range map[string]*string{"model_class": &c.ModelClass, "free_model_class": &c.FreeModelClass} {
		if s, ok := obj[key].(string); ok && (s == "nano" || s == "standard" || s == "premium") {
			*dst = s
		}
	}
	if n, ok := obj["regen_max"].(float64); ok && n >= 1 && n <= 5 {
		c.RegenMax = int(n)
	}
	if n, ok := obj["count"].(float64); ok && n >= 1 && n <= maxCount {
		c.Count = int(n)
	}
	if n, ok := obj["story_count"].(float64); ok && n >= 0 && n <= maxStoryCount {
		c.StoryCount = int(n)
	}
	return c
}

// Plan is what the plan allows for one business.
type Plan struct {
	Count int
	// Stories is the day's story ideas: config story_count for a plan with marketflow_story_ideas
	// (and the platform tenant), 0 otherwise. They come on top of Count.
	Stories  int
	Platform bool // the platform owner's tenant: never blocked
	Demo     bool // the public demo: seeds only, never a model call
}

// PlanFor turns the entitlements into the day's number of ideas. A plan without the limit (an
// older catalogue) gets defaultCount; -1 is unlimited, kept to maxCount ideas.
func PlanFor(e *subscriptions.Entitlements, platform bool, cfg Config) Plan {
	p := Plan{Count: defaultCount, Platform: platform}
	if e != nil {
		if n, ok := e.Limits[LimitKey]; ok {
			switch {
			case n < 0:
				p.Count = 5
			case n > 0:
				p.Count = n
			default:
				p.Count = 0
			}
		}
		p.Demo = e.IsDemoBypass && e.Exempt && !platform
	}
	if cfg.Count > 0 && (platform || cfg.Count < p.Count) {
		p.Count = cfg.Count
	}
	if platform && p.Count < defaultCount {
		p.Count = 5
	}
	if p.Count > maxCount {
		p.Count = maxCount
	}
	if p.Count > 0 && (platform || (e != nil && slices.Contains(e.Features, creative.FeatureStoryIdeas))) {
		p.Stories = cfg.StoryCount
	}
	return p
}

// limitItems keeps at most p.Count video and poster ideas and p.Stories story ideas, in order.
func limitItems(list []Prompt, p Plan) []Prompt {
	out := make([]Prompt, 0, len(list))
	ideas, stories := 0, 0
	for _, it := range list {
		if it.Format == FormatStory {
			if it.Story != nil && stories < p.Stories {
				stories++
				out = append(out, it)
			}
			continue
		}
		if ideas < p.Count {
			ideas++
			out = append(out, it)
		}
	}
	return out
}

// withoutStories is the video and poster ideas only (the autopilot and the content planner read
// those; a story idea is a whole series and is only filled in by the owner).
func withoutStories(list []Prompt) []Prompt {
	out := make([]Prompt, 0, len(list))
	for _, it := range list {
		if it.Format != FormatStory {
			out = append(out, it)
		}
	}
	return out
}

// Offerings lists a business's best sellers (creative.TopOfferings).
type Offerings interface {
	Top(ctx context.Context, tenantID uuid.UUID, limit int) ([]creative.TopOffering, error)
}

// Service reads, writes and caches the day's sets.
type Service struct {
	db           *ent.Client
	rdb          *redis.Client
	subs         *subscriptions.Client
	top          Offerings
	aiURL        string
	key          string
	hc           *http.Client
	platformSlug string
	language     func(t *ent.Tenant) string
	logger       *zap.Logger
	now          func() time.Time
	// claim takes a fleet-wide lock (sharedcache.ClaimOnce); tests replace it.
	claim func(ctx context.Context, key string, ttl time.Duration) bool

	mu          sync.Mutex
	aiDownUntil time.Time
}

// New builds the service. top may be nil (the model then reads the knowledge base offerings only).
func New(db *ent.Client, rdb *redis.Client, subs *subscriptions.Client, top Offerings, aiURL, serviceKey, platformSlug string, logger *zap.Logger) *Service {
	return &Service{db: db, rdb: rdb, subs: subs, top: top, aiURL: strings.TrimSuffix(aiURL, "/"), key: serviceKey,
		hc: &http.Client{Timeout: genTimeout}, platformSlug: platformSlug, logger: logger.Named("today-prompts"),
		now: time.Now, claim: sharedcache.ClaimOnce, language: func(*ent.Tenant) string { return "" }}
}

// WithLanguage sets how the business's ad language is read (marketingos.AdLanguageFor).
func (s *Service) WithLanguage(f func(t *ent.Tenant) string) *Service {
	if f != nil {
		s.language = f
	}
	return s
}

func cacheKey(tenantID uuid.UUID) string { return keyPrefix + tenantID.String() }

// Invalidate drops a business's cached set, so the next read writes it again from the new brand
// context, research or catalogue (within the day's regen_max). A nil client does nothing.
func Invalidate(ctx context.Context, rdb *redis.Client, tenantID uuid.UUID) {
	if rdb == nil || tenantID == uuid.Nil {
		return
	}
	_ = rdb.Del(ctx, cacheKey(tenantID)).Err()
}

// Invalidate is the package Invalidate on the service's Redis.
func (s *Service) Invalidate(ctx context.Context, tenantID uuid.UUID) {
	Invalidate(ctx, s.rdb, tenantID)
}

// localDate is the business's date and local time now.
func (s *Service) localDate(t *ent.Tenant) (string, time.Time) {
	tz := "Africa/Nairobi"
	if t.Timezone != nil && *t.Timezone != "" {
		tz = *t.Timezone
	}
	loc, err := time.LoadLocation(tz)
	if err != nil {
		loc = time.FixedZone("EAT", 3*3600)
	}
	now := s.now().In(loc)
	return now.Format("2006-01-02"), now
}

func (s *Service) config(ctx context.Context, tenantID uuid.UUID) Config {
	return ReadConfig(svcconfig.Object(ctx, s.db, tenantID, ConfigKey))
}

func (s *Service) plan(ctx context.Context, t *ent.Tenant, cfg Config) Plan {
	var e *subscriptions.Entitlements
	if s.subs != nil {
		e = s.subs.GetEntitlements(ctx, t.ID.String())
	}
	return PlanFor(e, s.platformSlug != "" && t.Slug == s.platformSlug, cfg)
}

// Cached is the business's set for its date when one was written, for the autopilot (no model call).
func (s *Service) Cached(ctx context.Context, tenantID uuid.UUID) ([]Prompt, bool) {
	t, err := s.db.Tenant.Get(ctx, tenantID)
	if err != nil {
		return nil, false
	}
	date, _ := s.localDate(t)
	return Cached(ctx, s.rdb, tenantID, date)
}

// Cached reads a business's set for date from Redis.
func Cached(ctx context.Context, rdb *redis.Client, tenantID uuid.UUID, date string) ([]Prompt, bool) {
	if rdb == nil {
		return nil, false
	}
	raw, err := rdb.Get(ctx, cacheKey(tenantID)).Bytes()
	if err != nil {
		return nil, false
	}
	var d Today
	if json.Unmarshal(raw, &d) != nil || d.Date != date {
		return nil, false
	}
	// Story ideas stay with the owner's Story series form.
	items := withoutStories(d.Items)
	return items, len(items) > 0
}

// Get is the owner's view: today's set, or the seeds while it is written (Generating). A miss starts
// the writing in the background, within the day's regen_max.
func (s *Service) Get(ctx context.Context, tenantID uuid.UUID) (Today, error) {
	t, err := s.db.Tenant.Get(ctx, tenantID)
	if err != nil {
		return Today{}, err
	}
	cfg := s.config(ctx, tenantID)
	date, now := s.localDate(t)
	out := Today{Enabled: cfg.Enabled, Date: date, Items: []Prompt{}}
	if !cfg.Enabled {
		return out, nil
	}
	p := s.plan(ctx, t, cfg)
	if p.Count <= 0 {
		return out, nil
	}
	if s.rdb != nil {
		if raw, err := s.rdb.Get(ctx, cacheKey(tenantID)).Bytes(); err == nil {
			var d Today
			if json.Unmarshal(raw, &d) == nil && d.Date == date && len(d.Items) > 0 {
				d.Enabled = true
				// A plan without marketflow_story_ideas (or one that lost it today) sees none.
				d.Items = limitItems(d.Items, p)
				return d, nil
			}
		}
	}
	out.Source = "seed"
	out.Items = limitItems(Seeds(t, s.platformSlug, now.Month()), p)
	if !p.Demo && s.rdb != nil && s.aiURL != "" {
		out.Generating = true
		go func() {
			gctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), genTimeout+10*time.Second)
			defer cancel()
			if err := s.Generate(gctx, t, cfg, p); err != nil && !errors.Is(err, ErrBusy) {
				s.logger.Info("today's ideas not written on demand", zap.String("tenant", t.Slug), zap.Error(err))
			}
		}()
	}
	return out, nil
}

// ErrBusy is a set that is being written, or was written regen_max times today, or a model that
// is down for a while: the caller keeps what it has.
var ErrBusy = errors.New("today's ideas: not now")

// Generate writes the business's set for today and caches it.
func (s *Service) Generate(ctx context.Context, t *ent.Tenant, cfg Config, p Plan) error {
	if s.rdb == nil || s.aiURL == "" || p.Demo || p.Count <= 0 {
		return ErrBusy
	}
	date, _ := s.localDate(t)
	if !s.aiUp() {
		return ErrBusy
	}
	// One at a time (the lock lapses after genLockTTL, so a lost writer never blocks the day), and
	// at most regen_max sets a business a day; the platform tenant is never held back.
	if !s.claim(ctx, keyPrefix+"lock:"+t.ID.String()+":"+date, genLockTTL) {
		return ErrBusy
	}
	countKey := keyPrefix + "gen:" + t.ID.String() + ":" + date
	n, err := s.rdb.Incr(ctx, countKey).Result()
	if err != nil {
		return err
	}
	if n == 1 {
		_ = s.rdb.Expire(ctx, countKey, 36*time.Hour).Err()
	}
	if int(n) > cfg.RegenMax && !p.Platform {
		return ErrBusy
	}
	var d Today
	if shareddefaults.IsFLP(t) {
		shared, err := s.shared(ctx, t, cfg, date)
		if err != nil {
			return err
		}
		d = Today{Source: "shared", Items: Fill(withoutClosedPlays(shared, t), t)}
	} else {
		items, err := s.write(ctx, t, cfg, p, date)
		if err != nil {
			return err
		}
		d = Today{Source: "generated", Items: items}
	}
	d.Enabled, d.Date, d.GeneratedAt = true, date, s.now().UTC()
	return s.store(ctx, cacheKey(t.ID), d)
}

func (s *Service) store(ctx context.Context, key string, d Today) error {
	b, err := json.Marshal(d)
	if err != nil {
		return err
	}
	return s.rdb.Set(ctx, key, b, cacheTTL).Err()
}

// shared is the Forever set for date: written once a day for every distributor, at platform scope.
func (s *Service) shared(ctx context.Context, t *ent.Tenant, cfg Config, date string) ([]Prompt, error) {
	key := keyPrefix + "shared:flp:" + date
	if raw, err := s.rdb.Get(ctx, key).Bytes(); err == nil {
		var d Today
		if json.Unmarshal(raw, &d) == nil && len(d.Items) > 0 {
			return d.Items, nil
		}
	}
	if !s.claim(ctx, key+":lock", genLockTTL) {
		return nil, ErrBusy // another distributor's request is writing it
	}
	var offers []offering
	for _, o := range shareddefaults.FeaturedOfferings(t) {
		offers = append(offers, offering{Name: o.Name, Description: trim(o.Description, 240), BestSeller: true})
	}
	body := map[string]any{"shared": true, "business_type": "flp", "date": date, "count": sharedCount,
		"model_class": cfg.ModelClass, "offerings": offers, "market_facts": shareddefaults.SharedComplaints(t, nil), "language": s.language(t)}
	// Story ideas for Forever distributors on a plan with marketflow_story_ideas (owner, 2026-12-24):
	// written once into the shared set at the platform's story_count, since one set serves every
	// distributor. Each distributor's Get keeps them only when its plan has story ideas, and its own
	// story_count can lower the number it sees (limitItems).
	if n := s.sharedStoryCount(ctx); n > 0 {
		body["story_count"] = n
	}
	if s.db != nil {
		// Without plays the ideas are written as before.
		if plays, err := marketingos.SharedPlays(ctx, s.db, "flp"); err != nil {
			s.logger.Warn("today's ideas: shared plays", zap.Error(err))
		} else if len(plays) > 0 {
			body["plays"] = plays
		}
	}
	items, err := s.call(ctx, body)
	if err != nil {
		return nil, err
	}
	if err := s.store(ctx, key, Today{Date: date, Source: "shared", Items: items}); err != nil {
		return nil, err
	}
	return items, nil
}

// withoutClosedPlays leaves out the shared ideas that follow a play this distributor gave up. When
// that is all of them, they stay: an empty day helps nobody.
func withoutClosedPlays(list []Prompt, t *ent.Tenant) []Prompt {
	out := make([]Prompt, 0, len(list))
	for _, p := range list {
		if !marketingos.ClosedPlay(t.Metadata, p.Play) {
			out = append(out, p)
		}
	}
	if len(out) == 0 {
		return list
	}
	return out
}

// sharedStoryCount is the platform row's story_count (no tenant's fields), the default without a
// database.
func (s *Service) sharedStoryCount(ctx context.Context) int {
	if s.db == nil {
		return defaultStoryCount
	}
	return ReadConfig(svcconfig.Object(ctx, s.db, uuid.Nil, ConfigKey)).StoryCount
}

type offering struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Price       string `json:"price,omitempty"`
	BestSeller  bool   `json:"best_seller,omitempty"`
}

// write asks the team for one business's set, best sellers first.
func (s *Service) write(ctx context.Context, t *ent.Tenant, cfg Config, p Plan, date string) ([]Prompt, error) {
	var offers []offering
	if s.top != nil {
		if top, err := s.top.Top(ctx, t.ID, 8); err == nil {
			for _, o := range top {
				it := offering{Name: o.Name, Description: trim(o.Description, 240), BestSeller: o.QuantitySold > 0}
				if o.Price != nil && *o.Price > 0 {
					it.Price = fmt.Sprintf("KES %.0f", *o.Price)
				}
				offers = append(offers, it)
			}
		}
	}
	class := cfg.ModelClass
	if p.Count <= 1 && !p.Platform {
		class = cfg.FreeModelClass // a free plan's single idea
	}
	body := map[string]any{"tenant_id": t.ID.String(), "date": date, "count": p.Count, "model_class": class,
		"business_type": t.BusinessType, "offerings": offers, "language": s.language(t), "place": Place(t)}
	if p.Stories > 0 {
		// Story ideas (format "story") come back in the same list, each with the whole form.
		body["story_count"] = p.Stories
	}
	return s.call(ctx, body)
}

// call posts to marketflow-ai once; a failure backs the model off for aiDownBackoff, so the daily
// job does not wait out the timeout for every business while marketflow-ai is down.
func (s *Service) call(ctx context.Context, body map[string]any) ([]Prompt, error) {
	b, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.aiURL+"/api/v1/internal/os/today-prompts", bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-API-Key", s.key)
	resp, err := s.hc.Do(req)
	if err != nil {
		s.aiDown()
		return nil, err
	}
	defer resp.Body.Close()
	rb, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode >= 500 {
		s.aiDown()
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("today's ideas: marketflow-ai answered %d: %s", resp.StatusCode, trim(string(rb), 200))
	}
	var out struct {
		Prompts []Prompt `json:"prompts"`
	}
	if err := json.Unmarshal(rb, &out); err != nil {
		return nil, err
	}
	if len(out.Prompts) == 0 {
		return nil, fmt.Errorf("today's ideas: none came back")
	}
	return out.Prompts, nil
}

func (s *Service) aiUp() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.now().After(s.aiDownUntil)
}

func (s *Service) aiDown() {
	s.mu.Lock()
	s.aiDownUntil = s.now().Add(aiDownBackoff)
	s.mu.Unlock()
}

// RunDaily writes ahead the day's sets at each business's configured time, every 15 minutes
// until ctx ends: paying plans (3 ideas and up), the platform tenant and Forever distributors (one
// shared set). One business at a time, at most perTick a tick.
func (s *Service) RunDaily(ctx context.Context) {
	t := time.NewTicker(15 * time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if n := s.tick(ctx, 40); n > 0 {
				s.logger.Info("today's ideas written ahead", zap.Int("businesses", n))
			}
		}
	}
}

// tick writes at most perTick sets and returns how many it wrote.
func (s *Service) tick(ctx context.Context, perTick int) int {
	if s.rdb == nil || s.aiURL == "" {
		return 0
	}
	written := 0
	var after uuid.UUID
	for written < perTick && s.aiUp() {
		q := s.db.Tenant.Query().Order(ent.Asc(enttenant.FieldID)).Limit(200)
		if after != uuid.Nil {
			q = q.Where(enttenant.IDGT(after))
		}
		list, err := q.All(ctx)
		if err != nil || len(list) == 0 {
			return written
		}
		for _, t := range list {
			if ctx.Err() != nil || written >= perTick {
				return written
			}
			if cfg, p, ok := s.due(ctx, t); ok {
				if err := s.Generate(ctx, t, cfg, p); err == nil {
					written++
				} else if !errors.Is(err, ErrBusy) {
					s.logger.Warn("today's ideas not written ahead", zap.String("tenant", t.Slug), zap.Error(err))
				}
			}
		}
		after = list[len(list)-1].ID
		if len(list) < 200 {
			break
		}
	}
	return written
}

// due reports a business whose set should be written ahead now.
func (s *Service) due(ctx context.Context, t *ent.Tenant) (Config, Plan, bool) {
	cfg := s.config(ctx, t.ID)
	if !cfg.Enabled {
		return cfg, Plan{}, false
	}
	date, now := s.localDate(t)
	if now.Sub(time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())) < cfg.Time {
		return cfg, Plan{}, false
	}
	if _, ok := Cached(ctx, s.rdb, t.ID, date); ok {
		return cfg, Plan{}, false
	}
	p := s.plan(ctx, t, cfg)
	return cfg, p, p.Count > 0 && !p.Demo && (p.Platform || p.Count >= defaultCount || shareddefaults.IsFLP(t))
}

func trim(s string, n int) string {
	if r := []rune(strings.TrimSpace(s)); len(r) > n {
		return string(r[:n])
	}
	return strings.TrimSpace(s)
}

//go:embed seeds.json
var seedsJSON []byte

var seedSets = func() map[string][]Prompt {
	m := map[string][]Prompt{}
	if err := json.Unmarshal(seedsJSON, &m); err != nil {
		panic("todayprompts: seeds.json: " + err.Error())
	}
	return m
}()

// Seeds are the written-ahead ideas for a business while its day's set is not ready: the platform
// tenant's own, Hadia's, the Forever set (with the distributor's name) or the general set, those
// of the month first and never one from another season.
func Seeds(t *ent.Tenant, platformSlug string, month time.Month) []Prompt {
	set := "generic"
	switch {
	case platformSlug != "" && t.Slug == platformSlug:
		set = "platform"
	case shareddefaults.IsFLP(t):
		set = "flp"
	case seedSets[t.Slug] != nil:
		set = t.Slug
	}
	var out []Prompt
	for _, p := range seedSets[set] {
		if len(p.Months) == 0 || containsMonth(p.Months, int(month)) {
			p.Months = nil
			out = append(out, p)
		}
	}
	return Fill(out, t)
}

// Place is the business's own town (the profile's business_city, creative.MetaBusinessCity), ""
// when it set none. A seed or an idea never names a town the business did not give (owner
// 2026-12-05: Digitika is in Kisumu, a seed said Nairobi).
func Place(t *ent.Tenant) string {
	if t == nil {
		return ""
	}
	s, _ := t.Metadata[creative.MetaBusinessCity].(string)
	return strings.TrimSpace(s)
}

func containsMonth(list []int, m int) bool {
	for _, v := range list {
		if v == m {
			return true
		}
	}
	return false
}

// Fill writes the business's own name and town into a seed or the shared Forever set, a story
// idea's whole form included. With no town the phrase is left out ("parents in {{place}}" reads
// "parents").
func Fill(list []Prompt, t *ent.Tenant) []Prompt {
	business := ""
	if t != nil {
		business = strings.TrimSpace(t.Name)
	}
	if business == "" {
		business = "us"
	}
	place := Place(t)
	fill := func(s string) string {
		s = strings.ReplaceAll(s, "{{business}}", business)
		if place == "" {
			s = strings.ReplaceAll(s, " in {{place}}", "")
		}
		return strings.ReplaceAll(s, "{{place}}", place)
	}
	out := make([]Prompt, 0, len(list))
	for _, p := range list {
		p.Prompt, p.Title, p.Audience = fill(p.Prompt), fill(p.Title), fill(p.Audience)
		if p.Story != nil {
			// A copy: seeds are shared by every business, so the original is never written to.
			st := *p.Story
			st.Premise, st.CTA = fill(st.Premise), fill(st.CTA)
			st.Beats = make([]string, len(p.Story.Beats))
			for i, b := range p.Story.Beats {
				st.Beats[i] = fill(b)
			}
			st.Cast = make([]creative.StoryCast, len(p.Story.Cast))
			for i, c := range p.Story.Cast {
				c.Role, c.Look = fill(c.Role), fill(c.Look)
				st.Cast[i] = c
			}
			p.Story = &st
		}
		out = append(out, p)
	}
	return out
}
