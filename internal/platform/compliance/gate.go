// Package compliance is the one gate every piece of marketing passes before it goes out in the
// business's name (owner, 2026-12-26): approving an ad, scheduling or editing a post, boosting, a
// campaign, a sequence and a lead page. marketflow-ai reads the words against the business's banned
// claims, its business type's rules and its facts (POST /api/v1/internal/os/compliance-review).
//
// A banned claim, a breach of the rules and a category that may not be advertised always stop it.
// Anything softer stops it until an owner or admin says why it is right; that reason is kept in the
// audit log. An automatic run never gets past either. Only new content is checked: posts already
// scheduled go out as they are.
package compliance

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"go.uber.org/zap"

	sharedcache "github.com/Bengo-Hub/cache"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/httpapi"
	"github.com/bengobox/marketflow-api/internal/modules/audit"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
)

// Settings (service config, platform row with a tenant's own on top where it says so).
const (
	// KeyGate switches the gate ("off" turns it off; platform only).
	KeyGate = "compliance.gate"
	// KeyFrom is when the gate starts for content made before it (RFC 3339, platform only).
	KeyFrom = "compliance.gate_from"
	// KeyBlocked lists the restricted categories nobody may advertise (platform only).
	KeyBlocked = "compliance.blocked_categories"

	defaultBlocked = "tobacco,drugs,weapons"
)

// EventOverride is the audit event of a person going ahead with a reason.
const EventOverride = "compliance.override"

// Verdict states and finding classes, as marketflow-ai names them.
const (
	StatusPass    = "pass"
	StatusBlocked = "blocked"
	StatusQuality = "quality"

	ClassRestricted = "restricted"
)

const (
	// verdictTTL is how long the same words keep their verdict, so a second try and a post of the
	// approved words are answered at once and the same way.
	verdictTTL = 24 * time.Hour
	// wordsTTL is how long a file's words are kept; the file itself never changes.
	wordsTTL = 7 * 24 * time.Hour
	// minReason and maxReason bound the reason of an override, in letters.
	minReason = 5
	maxReason = 500
	// budget is how long a person waits for the gate, and longWork how long a route with the gate
	// in it may take to answer (the ingress gives up after 60 s).
	budget   = 42 * time.Second
	longWork = 55 * time.Second
	// partLines and partText (bytes) are what marketflow-ai reads whole in one review
	// (team.maxReviewLines, maxReviewText); maxParts bounds the reviews of one page.
	partLines = 40
	partText  = 6000
	maxParts  = 6
)

// Request prepares a route that passes the gate: its answer may take longer than the server's usual
// limit.
func Request(w http.ResponseWriter) { httpapi.AllowLongWork(w, longWork) }

// Patience bounds how long a person waits for the gate, so there is time left to answer. Only the
// gate's own calls take this context: what the caller does afterwards keeps its own.
func Patience(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, budget)
}

// Line is one named text: the headline, the caption, message 2.
type Line struct {
	Key  string `json:"key"`
	Text string `json:"text"`
}

// Finding is one problem in one line. Blocks is true for what nobody can wave through.
type Finding struct {
	Class  string `json:"class"`
	Line   string `json:"line"`
	Quote  string `json:"quote,omitempty"`
	Reason string `json:"reason"`
	Fix    string `json:"fix,omitempty"`
	Blocks bool   `json:"blocks"`
}

// Verdict is the review of a set of lines. Rewrite holds an honest wording for the flagged ones.
type Verdict struct {
	Status   string            `json:"status"`
	Findings []Finding         `json:"findings"`
	Rewrite  map[string]string `json:"rewrite,omitempty"`
	// Full is false when only the rules in code were read, not the model's doubts.
	Full  bool   `json:"full"`
	Rules string `json:"rules,omitempty"`
}

// Check is one thing about to go out.
type Check struct {
	TenantID uuid.UUID
	// Subject and SubjectID name it in the audit log ("creative_version", "publish_job").
	Subject   string
	SubjectID *uuid.UUID
	Lines     []Line
	// Offering is what it sells and Facts what it may rely on besides the brand context.
	Offering string
	Facts    string
	// Reason is why an owner or admin goes ahead with softer findings.
	Reason string
	By     *uuid.UUID
	// Automatic is a run nobody is watching: it never goes ahead with a finding.
	Automatic bool
}

// Refusal is an error: these words may not go out as they are.
type Refusal struct {
	Verdict
	// MayOverride is true when this person can go ahead with a reason.
	MayOverride bool
	// Correct is the route (under /api/v1) that has the team put the words right, "" when there is
	// none.
	Correct string
}

func (r *Refusal) Error() string {
	if len(r.Findings) == 0 {
		return "these words need a change before they can go out"
	}
	f := r.Findings[0]
	if f.Quote == "" {
		return f.Reason
	}
	return "\"" + f.Quote + "\": " + f.Reason
}

// Blocked reports whether something in it can never go out.
func (r *Refusal) Blocked() bool { return r.Status == StatusBlocked }

// ErrUnavailable is a gate that got no answer. Nothing goes out unread.
var ErrUnavailable = errors.New("the words could not be checked just now; try again in a minute")

// Reviewer reads lines, and the words an uploaded file shows (Client in production).
type Reviewer interface {
	Review(ctx context.Context, tenantID uuid.UUID, lines []Line, offering, facts string) (Verdict, error)
	MediaWords(ctx context.Context, tenantID uuid.UUID, link string, video bool) (Words, error)
}

// Gate decides. A nil Gate lets everything pass (tests, a service without marketflow-ai).
type Gate struct {
	DB     *ent.Client
	AI     Reviewer
	Cache  *sharedcache.Aside
	Logger *zap.Logger
	// Categories lists the restricted categories in words (creative.RestrictedCategories).
	Categories func(texts ...string) []string
	// MayOverride reports whether the signed-in person may go ahead with a reason; nil says no.
	MayOverride func(ctx context.Context, tenantID uuid.UUID) bool
}

// New builds the gate over marketflow-ai at url. Without an address it is nil, which checks nothing
// (a development machine without marketflow-ai).
func New(db *ent.Client, url, key string, cache *sharedcache.Aside, categories func(...string) []string, logger *zap.Logger) *Gate {
	if strings.TrimSpace(url) == "" {
		return nil
	}
	return &Gate{DB: db, AI: &Client{URL: url, Key: key}, Cache: cache, Categories: categories, Logger: logger.Named("compliance")}
}

// On reports whether the gate is switched on.
func (g *Gate) On(ctx context.Context) bool {
	return g != nil && g.AI != nil && !strings.EqualFold(g.setting(ctx, KeyGate), "off")
}

// setting is a platform setting, "" when it is unset.
func (g *Gate) setting(ctx context.Context, key string) string {
	if g.DB == nil {
		return ""
	}
	return strings.TrimSpace(svcconfig.Value(ctx, g.DB, uuid.Nil, key))
}

// Covers reports whether content made at made is new enough to be checked.
func (g *Gate) Covers(ctx context.Context, made time.Time) bool {
	return covers(g.setting(ctx, KeyFrom), made)
}

func covers(from string, made time.Time) bool {
	t, err := time.Parse(time.RFC3339, from)
	return err != nil || !made.Before(t)
}

// Pass returns nil when the words may go out, a *Refusal when they may not, and ErrUnavailable when
// nobody could read them.
func (g *Gate) Pass(ctx context.Context, c Check) error {
	lines := clean(c.Lines)
	if len(lines) == 0 || !g.On(ctx) {
		return nil
	}
	v, err := g.review(ctx, c, lines)
	if err != nil {
		g.Logger.Warn("compliance gate: no answer", zap.String("tenant_id", c.TenantID.String()), zap.String("subject", c.Subject), zap.Error(err))
		return ErrUnavailable
	}
	if !v.Full && c.Automatic && v.Status == StatusPass {
		return ErrUnavailable // nobody is watching: wait for the whole review
	}
	if blocked := g.blockedCategories(ctx, lines); len(blocked) > 0 {
		v.Status, v.Findings = StatusBlocked, append(blocked, v.Findings...)
	}
	if v.Status == StatusPass {
		return nil
	}
	ref := &Refusal{Verdict: v}
	if v.Status == StatusBlocked || c.Automatic || g.MayOverride == nil || !g.MayOverride(ctx, c.TenantID) {
		return ref
	}
	ref.MayOverride = true
	reason := strings.TrimSpace(c.Reason)
	if n := len([]rune(reason)); n < minReason || n > maxReason {
		return ref
	}
	audit.Tenant(ctx, g.DB, g.Logger, c.TenantID, EventOverride, c.Subject, c.SubjectID, map[string]any{
		"reason": reason, "findings": v.Findings, "by": c.By, "rules": v.Rules, "words": Hash(lines)})
	return nil
}

// review reads all the lines, a long page in parts at the same time.
func (g *Gate) review(ctx context.Context, c Check, lines []Line) (Verdict, error) {
	parts, cut := split(lines)
	if len(parts) == 1 {
		return g.reviewPart(ctx, c, parts[0])
	}
	tooLong := len(parts) > maxParts
	if tooLong {
		parts = parts[:maxParts]
	}
	got, errs := make([]Verdict, len(parts)), make([]error, len(parts))
	var wg sync.WaitGroup
	for i := range parts {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = ErrUnavailable // what a panic leaves
			defer sharedcache.Recover(g.Logger, "compliance gate part")
			got[i], errs[i] = g.reviewPart(ctx, c, parts[i])
		}()
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return Verdict{}, err
	}
	out := Verdict{Status: StatusPass, Full: true, Rules: got[0].Rules, Rewrite: map[string]string{}}
	for _, v := range got {
		out.Findings = append(out.Findings, v.Findings...)
		out.Full = out.Full && v.Full
		if v.Status == StatusBlocked || out.Status == StatusPass {
			out.Status = v.Status
		}
		for k, text := range v.Rewrite {
			if !cut[k] { // a piece of a text is not the whole text
				out.Rewrite[k] = text
			}
		}
	}
	if tooLong { // it blocks: a claim that may never go out can stand in the part nobody read
		out.Findings = append([]Finding{{Class: "quality", Line: "length", Blocks: true,
			Reason: "This is too long to be read whole.", Fix: "Shorten it."}}, out.Findings...)
		out.Status = StatusBlocked
	}
	return out, nil
}

// split cuts lines into parts marketflow-ai reads whole. cut names the texts that were too long for
// one part.
func split(lines []Line) (parts [][]Line, cut map[string]bool) {
	cut = map[string]bool{}
	var part []Line
	size := 0
	add := func(l Line) {
		if len(part) > 0 && (len(part) == partLines || size+len(l.Text) > partText) {
			parts, part, size = append(parts, part), nil, 0
		}
		part, size = append(part, l), size+len(l.Text)
	}
	for _, l := range lines {
		for len(l.Text) > partText {
			at := strings.LastIndexAny(l.Text[:partText], " \n")
			if at <= 0 {
				at = partText
				for at > 0 && !utf8.RuneStart(l.Text[at]) {
					at--
				}
			}
			cut[l.Key] = true
			add(Line{Key: l.Key, Text: l.Text[:at]})
			l.Text = strings.TrimSpace(l.Text[at:])
		}
		if l.Text != "" {
			add(l)
		}
	}
	if len(part) > 0 {
		parts = append(parts, part)
	}
	return parts, cut
}

// reviewPart asks marketflow-ai, or takes the verdict these same words got before.
func (g *Gate) reviewPart(ctx context.Context, c Check, lines []Line) (Verdict, error) {
	key := "marketflow:compliance:" + c.TenantID.String() + ":" + Hash(append([]Line{{"offering", c.Offering}, {"facts", c.Facts}}, lines...))
	return kept(ctx, g, key, func(ctx context.Context) (Verdict, time.Duration, error) {
		v, err := g.AI.Review(ctx, c.TenantID, lines, c.Offering, c.Facts)
		if err != nil || !v.Full {
			return v, 0, err
		}
		return v, verdictTTL, nil
	})
}

// Words reads what one of the tenant's stored files says; file names it (its checksum or id), so
// the same file is read once. ErrUnavailable when nobody could read it in time.
func (g *Gate) Words(ctx context.Context, tenantID uuid.UUID, file, link string, video bool) (Words, error) {
	out, err := kept(ctx, g, "marketflow:compliance:file:"+tenantID.String()+":"+file, func(ctx context.Context) (Words, time.Duration, error) {
		w, err := g.AI.MediaWords(ctx, tenantID, link, video)
		return w, wordsTTL, err
	})
	if err != nil {
		g.Logger.Warn("compliance gate: file not read", zap.String("tenant_id", tenantID.String()), zap.String("file", file), zap.Error(err))
		return out, ErrUnavailable
	}
	return out, nil
}

// kept is fetch with its answer kept in the cache. The caller waits as long as ctx lets it; the
// work goes on after that, so the next try finds the answer ready.
func kept[T any](ctx context.Context, g *Gate, key string, fetch func(context.Context) (T, time.Duration, error)) (T, error) {
	type answer struct {
		v   T
		err error
	}
	done := make(chan answer, 1)
	go func() {
		a := answer{err: ErrUnavailable} // what a panic leaves
		defer func() { done <- a }()
		defer sharedcache.Recover(g.Logger, "compliance gate")
		a.v, a.err = sharedcache.GetOrSetTTL(context.WithoutCancel(ctx), g.Cache, key, fetch)
	}()
	select {
	case a := <-done:
		return a.v, a.err
	case <-ctx.Done():
		var zero T
		return zero, ctx.Err()
	}
}

// blockedCategories finds what may not be advertised at all.
func (g *Gate) blockedCategories(ctx context.Context, lines []Line) []Finding {
	if g.Categories == nil {
		return nil
	}
	list := g.setting(ctx, KeyBlocked)
	if list == "" {
		list = defaultBlocked
	}
	never := map[string]bool{}
	for _, k := range strings.Split(list, ",") {
		never[strings.ToLower(strings.TrimSpace(k))] = true
	}
	var out []Finding
	for _, l := range lines {
		for _, cat := range g.Categories(l.Text) {
			if never[cat] {
				out = append(out, Finding{Class: ClassRestricted, Line: l.Key, Blocks: true,
					Reason: "This is about " + cat + ", which may not be advertised.", Fix: "Take it out."})
			}
		}
	}
	return out
}

// clean drops empty lines.
func clean(in []Line) []Line {
	out := make([]Line, 0, len(in))
	for _, l := range in {
		if l.Text = strings.TrimSpace(l.Text); l.Text != "" {
			out = append(out, l)
		}
	}
	return out
}

// Hash names a set of lines: any edit gives another one.
func Hash(lines []Line) string {
	b, _ := json.Marshal(lines)
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:12])
}

// Write answers a gate error and reports whether err was one: 409 compliance_review with the
// verdict, or 503 compliance_unavailable.
func Write(w http.ResponseWriter, err error) bool {
	var ref *Refusal
	switch {
	case errors.As(err, &ref):
		httpapi.Error(w, http.StatusConflict, "compliance_review", ref.Error(), map[string]any{
			"status": ref.Status, "findings": ref.Findings, "rewrite": ref.Rewrite, "may_override": ref.MayOverride, "min_reason": minReason,
			"correct": ref.Correct})
	case errors.Is(err, ErrUnavailable):
		httpapi.Error(w, http.StatusServiceUnavailable, "compliance_unavailable", ErrUnavailable.Error(), nil)
	default:
		return false
	}
	return true
}
