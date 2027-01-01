// Package consentreconfirm asks a business's contacts whose marketing opt-in has no recorded source
// to confirm it (owner decision of 2026-12-01). Kenya's Data Protection Act 2019 (s.30, s.32 and
// the direct marketing rule in s.37) needs consent the business can show; a flag on an imported
// contact does not say when or how the person agreed, so Customer Match and other uses that need
// proof leave those contacts out (adsetup consentRecorded).
//
// The flow:
//   - An admin starts it from Settings, once, after seeing the count and the message. Each
//     contact is asked at most once ever (metadata.reconfirm marks it), so starting again only asks
//     contacts that were not reachable or did not exist the first time.
//   - The worker sends in small batches with a pause between sends, under a daily cap per
//     business and a cross-replica claim; a failed send waits 15 minutes, 30, then 60 (with up
//     to 20% jitter) and stops after max_attempts.
//   - Email when the contact has an address; otherwise WhatsApp from the business's own number,
//     only while the person's 24-hour window is open (they wrote to the business in the last
//     23h45m), as a free-form message with a link button. No template is used: a request to keep
//     receiving marketing is not a utility message.
//   - The link (signed, single use, 30 days) opens a public MarketFlow page with Yes and No. Yes
//     records consent_source "reconfirmed_<year>_<month>" with the time and channel, so Customer
//     Match includes the person. No records an opt-out on every channel. No answer changes
//     nothing, so the person stays out of Customer Match.
package consentreconfirm

import (
	"context"
	"encoding/json"
	"errors"
	"math/rand/v2"
	"strconv"
	"strings"
	"time"

	entsql "entgo.io/ent/dialect/sql"
	"github.com/Bengo-Hub/httpware/personname"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/activity"
	"github.com/bengobox/marketflow-api/internal/ent/contact"
	"github.com/bengobox/marketflow-api/internal/ent/lead"
	"github.com/bengobox/marketflow-api/internal/modules/contacts"
	"github.com/bengobox/marketflow-api/internal/notifications"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
)

// ConfigKey holds the settings as a JSON object (platform row, a tenant row may override fields):
// enabled, daily_cap, batch, pause_seconds, max_attempts, link_days, every_minutes.
const ConfigKey = "contacts.consent_reconfirm"

// MetaKey is the contact metadata object that records the request and the answer.
const MetaKey = "reconfirm"

// Audit events.
const (
	EventStarted  = "contacts.consent_reconfirm.started"
	EventAnswered = "contacts.consent_reconfirm.answered"
)

// Request states in metadata.reconfirm.state.
const (
	StateQueued    = "queued"
	StateSent      = "sent"
	StateFailed    = "failed"
	StateNoChannel = "no_channel"
	StateAnswered  = "answered"
)

// whatsAppWindow is a little under Meta's 24 hours, so a send never lands just past it.
const whatsAppWindow = 23*time.Hour + 45*time.Minute

var (
	// ErrOff is a business (or the platform) that switched the request off.
	ErrOff = errors.New("the consent check is switched off")
	// ErrRunning is a start while an earlier start is still sending.
	ErrRunning = errors.New("the consent check is still sending; wait until it has finished")
	// ErrNobody is a start with nobody to ask.
	ErrNobody = errors.New("no contact needs to confirm and can be reached now")
	// ErrAnswered is a second answer on the same link.
	ErrAnswered = errors.New("this choice was already recorded")
)

// Settings are the limits of the send.
type Settings struct {
	Enabled     bool
	DailyCap    int
	Batch       int
	Pause       time.Duration
	MaxAttempts int
	LinkDays    int
	Every       time.Duration
}

// DefaultSettings: 200 a day, 25 a batch, 2 seconds apart, 3 attempts, links for 30 days, a batch
// every 10 minutes.
func DefaultSettings() Settings {
	return Settings{Enabled: true, DailyCap: 200, Batch: 25, Pause: 2 * time.Second, MaxAttempts: 3, LinkDays: 30, Every: 10 * time.Minute}
}

// LoadSettings reads ConfigKey; a missing or out-of-range field keeps its default.
func LoadSettings(ctx context.Context, db *ent.Client, tid uuid.UUID) Settings {
	s := DefaultSettings()
	m := svcconfig.Object(ctx, db, tid, ConfigKey)
	switch v := m["enabled"].(type) {
	case bool:
		s.Enabled = v
	case string:
		s.Enabled = !strings.EqualFold(strings.TrimSpace(v), "off") && !strings.EqualFold(strings.TrimSpace(v), "false")
	}
	num := func(k string, lo, hi int) (int, bool) {
		var n int
		switch v := m[k].(type) {
		case float64:
			n = int(v)
		case string:
			x, err := strconv.Atoi(strings.TrimSpace(v))
			if err != nil {
				return 0, false
			}
			n = x
		default:
			return 0, false
		}
		return n, n >= lo && n <= hi
	}
	if n, ok := num("daily_cap", 1, 5000); ok {
		s.DailyCap = n
	}
	if n, ok := num("batch", 1, 200); ok {
		s.Batch = n
	}
	if n, ok := num("pause_seconds", 0, 60); ok {
		s.Pause = time.Duration(n) * time.Second
	}
	if n, ok := num("max_attempts", 1, 10); ok {
		s.MaxAttempts = n
	}
	if n, ok := num("link_days", 1, 90); ok {
		s.LinkDays = n
	}
	if n, ok := num("every_minutes", 5, 240); ok {
		s.Every = time.Duration(n) * time.Minute
	}
	return s
}

// Sender is notifications.Client.Send.
type Sender interface {
	Send(ctx context.Context, tenantID string, msg notifications.Message) error
}

// Service runs the consent check.
type Service struct {
	DB     *ent.Client
	Notif  Sender
	Links  *Links
	AppURL string
	Logger *zap.Logger
	Now    func() time.Time
	// Sleep waits between sends (time.Sleep that ends with ctx); tests replace it.
	Sleep func(ctx context.Context, d time.Duration)
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

func (s *Service) log() *zap.Logger {
	if s.Logger == nil {
		return zap.NewNop()
	}
	return s.Logger
}

// consentRecorded is the same test as Customer Match's (adsetup): an opt-in with a source.
func consentRecorded(meta map[string]any) bool {
	src, _ := meta["consent_source"].(string)
	src = strings.TrimSpace(src)
	return src != "" && src != "legacy_unverified"
}

// lastNine is a phone's last nine digits, the platform's one-number key.
func lastNine(phone string) string {
	var b strings.Builder
	for _, r := range phone {
		if r >= '0' && r <= '9' {
			b.WriteRune(r)
		}
	}
	d := b.String()
	if len(d) < 9 {
		return ""
	}
	return d[len(d)-9:]
}

func deref(p *string) string {
	if p == nil {
		return ""
	}
	return strings.TrimSpace(*p)
}

func validEmail(e string) bool {
	at := strings.LastIndex(e, "@")
	return at > 0 && at < len(e)-3 && strings.Contains(e[at:], ".") && !strings.ContainsAny(e, " \t")
}

// windows reads who wrote to the business on WhatsApp within the window: their phones' last nine
// digits and contact ids (inbound WhatsApp messages are kept as activities on the lead or contact).
func (s *Service) windows(ctx context.Context, tid uuid.UUID) (map[string]bool, map[uuid.UUID]bool) {
	digits, ids := map[string]bool{}, map[uuid.UUID]bool{}
	acts, err := s.DB.Activity.Query().Where(activity.TenantID(tid), activity.ActivityType("whatsapp"), activity.Direction("inbound"),
		activity.PerformedAtGTE(s.now().Add(-whatsAppWindow))).Limit(5000).All(ctx)
	if err != nil {
		return digits, ids
	}
	var leadIDs []uuid.UUID
	for _, a := range acts {
		switch a.EntityType {
		case "lead":
			leadIDs = append(leadIDs, a.EntityID)
		case "contact":
			ids[a.EntityID] = true
		}
	}
	if len(leadIDs) > 0 {
		if leads, err := s.DB.Lead.Query().Where(lead.TenantID(tid), lead.IDIn(leadIDs...)).All(ctx); err == nil {
			for _, l := range leads {
				if d := lastNine(deref(l.Phone)); d != "" {
					digits[d] = true
				}
			}
		}
	}
	return digits, ids
}

// candidate is a contact to ask and how it can be reached now.
type candidate struct {
	c        *ent.Contact
	email    string
	phone    string
	inWindow bool
}

func (c candidate) channel() string {
	switch {
	case c.email != "":
		return notifications.ChannelEmail
	case c.inWindow:
		return notifications.ChannelWhatsApp
	}
	return ""
}

// notAskedSQL holds for a contact never sent a request: no mark, or one left by a start that found
// no way to reach the person when its turn came.
func notAskedSQL(col string) string {
	return "(NOT jsonb_exists(COALESCE(" + col + ", '{}'::jsonb), '" + MetaKey + "') OR " + col + "->'" + MetaKey + "'->>'state' = '" + StateNoChannel + "')"
}

// candidates are the tenant's contacts with an opt-in flag on, no recorded source, never asked
// and not opted out.
func (s *Service) candidates(ctx context.Context, tid uuid.UUID) ([]candidate, error) {
	rows, err := s.DB.Contact.Query().
		Where(contact.TenantID(tid), contact.Or(contact.SubscribedEmail(true), contact.SubscribedSms(true)),
			func(sel *entsql.Selector) { sel.Where(entsql.ExprP(notAskedSQL(sel.C(contact.FieldMetadata)))) }).
		Order(ent.Asc(contact.FieldCreatedAt), ent.Asc(contact.FieldID)).Limit(50000).All(ctx)
	if err != nil {
		return nil, err
	}
	digits, ids := s.windows(ctx, tid)
	out := make([]candidate, 0, len(rows))
	for _, c := range rows {
		if consentRecorded(c.Metadata) || contacts.OptedOut([]*ent.Contact{c}) {
			continue
		}
		cd := candidate{c: c}
		if e := strings.ToLower(deref(c.Email)); validEmail(e) {
			cd.email = e
		}
		cd.phone = deref(c.Phone)
		d := deref(c.PhoneSubscriberDigits)
		if d == "" {
			d = lastNine(cd.phone)
		}
		cd.inWindow = cd.phone != "" && (ids[c.ID] || (d != "" && digits[d]))
		out = append(out, cd)
	}
	return out, nil
}

// Progress counts the requests sent so far by state and answer.
type Progress struct {
	Queued    int `json:"queued"`
	Sent      int `json:"sent"`
	Yes       int `json:"yes"`
	No        int `json:"no"`
	Failed    int `json:"failed"`
	NoChannel int `json:"no_channel"`
}

func (s *Service) progress(ctx context.Context, tid uuid.UUID) (Progress, error) {
	var p Progress
	rows, err := s.DB.QueryContext(ctx, `SELECT COALESCE(metadata->'`+MetaKey+`'->>'state',''), COALESCE(metadata->'`+MetaKey+`'->>'answer',''), count(*)
		FROM contacts WHERE tenant_id = $1 AND jsonb_exists(COALESCE(metadata, '{}'::jsonb), '`+MetaKey+`') GROUP BY 1, 2`, tid)
	if err != nil {
		return p, err
	}
	defer rows.Close()
	for rows.Next() {
		var state, answer string
		var n int
		if err := rows.Scan(&state, &answer, &n); err != nil {
			return p, err
		}
		switch {
		case state == StateQueued:
			p.Queued += n
		case state == StateSent:
			p.Sent += n
		case state == StateAnswered && answer == "yes":
			p.Yes += n
		case state == StateAnswered:
			p.No += n
		case state == StateFailed:
			p.Failed += n
		case state == StateNoChannel:
			p.NoChannel += n
		}
	}
	return p, rows.Err()
}

// Preview is what Settings shows before the start.
type Preview struct {
	Enabled bool `json:"enabled"`
	// Eligible contacts have an opt-in flag with no recorded source and were never asked.
	Eligible int `json:"eligible"`
	// ByEmail are asked by email; ByWhatsApp have no email but wrote on WhatsApp in the last day.
	ByEmail    int `json:"by_email"`
	ByWhatsApp int `json:"by_whatsapp"`
	// Unreachable have neither now; they stay out of Customer Match and can be asked later.
	Unreachable int      `json:"unreachable"`
	DailyCap    int      `json:"daily_cap"`
	LinkDays    int      `json:"link_days"`
	Progress    Progress `json:"progress"`
	Subject     string   `json:"subject"`
	EmailBody   string   `json:"email_body"`
	WhatsApp    string   `json:"whatsapp_text"`
	CanStart    bool     `json:"can_start"`
}

// Preview counts who would be asked and shows the message.
func (s *Service) Preview(ctx context.Context, tid uuid.UUID) (Preview, error) {
	t, err := s.DB.Tenant.Get(ctx, tid)
	if err != nil {
		return Preview{}, err
	}
	set := LoadSettings(ctx, s.DB, tid)
	cands, err := s.candidates(ctx, tid)
	if err != nil {
		return Preview{}, err
	}
	p := Preview{Enabled: set.Enabled, Eligible: len(cands), DailyCap: set.DailyCap, LinkDays: set.LinkDays}
	for _, c := range cands {
		switch c.channel() {
		case notifications.ChannelEmail:
			p.ByEmail++
		case notifications.ChannelWhatsApp:
			p.ByWhatsApp++
		default:
			p.Unreachable++
		}
	}
	if p.Progress, err = s.progress(ctx, tid); err != nil {
		return Preview{}, err
	}
	expires := s.now().AddDate(0, 0, set.LinkDays)
	p.Subject, p.EmailBody = EmailText(t.Name, "Jane", "your email address", "(the person's own link)", expires)
	p.WhatsApp = WhatsAppText(t.Name, "Jane", expires)
	p.CanStart = set.Enabled && p.Progress.Queued == 0 && p.ByEmail+p.ByWhatsApp > 0
	return p, nil
}

// StartResult is what a start queued.
type StartResult struct {
	RunID      string `json:"run_id"`
	Queued     int    `json:"queued"`
	ByEmail    int    `json:"by_email"`
	ByWhatsApp int    `json:"by_whatsapp"`
}

// Start queues every reachable eligible contact and records who started it. The worker sends.
func (s *Service) Start(ctx context.Context, tid uuid.UUID, by string) (StartResult, error) {
	set := LoadSettings(ctx, s.DB, tid)
	if !set.Enabled {
		return StartResult{}, ErrOff
	}
	if s.Links == nil {
		return StartResult{}, errors.New("links cannot be signed: no encryption key configured")
	}
	prog, err := s.progress(ctx, tid)
	if err != nil {
		return StartResult{}, err
	}
	if prog.Queued > 0 {
		return StartResult{}, ErrRunning
	}
	cands, err := s.candidates(ctx, tid)
	if err != nil {
		return StartResult{}, err
	}
	run := uuid.NewString()
	now := s.now().Format(time.RFC3339)
	res := StartResult{RunID: run}
	for _, c := range cands {
		ch := c.channel()
		if ch == "" {
			continue
		}
		patch := map[string]any{"state": StateQueued, "run": run, "queued_at": now, "by": by, "attempts": 0}
		ok, err := s.patch(ctx, tid, c.c.ID, patch, notAskedSQL("metadata"), nil)
		if err != nil {
			return res, err
		}
		if !ok {
			continue
		}
		res.Queued++
		if ch == notifications.ChannelEmail {
			res.ByEmail++
		} else {
			res.ByWhatsApp++
		}
	}
	if res.Queued == 0 {
		return res, ErrNobody
	}
	_, err = s.DB.AuditLog.Create().SetTenantID(tid).SetScope("tenant").SetEvent(EventStarted).SetActor(by).
		SetPayload(map[string]any{"run": run, "queued": res.Queued, "by_email": res.ByEmail, "by_whatsapp": res.ByWhatsApp,
			"daily_cap": set.DailyCap, "link_days": set.LinkDays}).Save(ctx)
	if err != nil {
		s.log().Warn("consent check audit", zap.Error(err))
	}
	return res, nil
}

// patch merges fields into metadata.reconfirm (and top into metadata itself) on one contact when
// cond holds, in one UPDATE; ok reports whether it matched.
func (s *Service) patch(ctx context.Context, tid, id uuid.UUID, fields map[string]any, cond string, top map[string]any) (bool, error) {
	fb, _ := json.Marshal(fields)
	if top == nil {
		top = map[string]any{}
	}
	tb, _ := json.Marshal(top)
	q := `UPDATE contacts SET metadata = (CASE WHEN jsonb_typeof(metadata) = 'object' THEN metadata ELSE '{}'::jsonb END) || $4::jsonb ||
		jsonb_build_object('` + MetaKey + `', COALESCE(CASE WHEN jsonb_typeof(metadata->'` + MetaKey + `') = 'object' THEN metadata->'` + MetaKey + `' END, '{}'::jsonb) || $3::jsonb),
		updated_at = now()
		WHERE tenant_id = $1 AND id = $2`
	if cond != "" {
		q += " AND " + cond
	}
	r, err := s.DB.ExecContext(ctx, q, tid, id, string(fb), string(tb))
	if err != nil {
		return false, err
	}
	n, _ := r.RowsAffected()
	return n > 0, nil
}

// hello greets by the first name, when the field holds one ("Customer 00" and "Registry owner" do not).
func hello(firstName string) string {
	if n := personname.Of(firstName, ""); n != "" {
		return "Hello " + n + ","
	}
	return "Hello,"
}

// EmailText is the request email. It says who asks, why (the Act), what each answer does and how
// to stop at any time; the link is the person's own.
func EmailText(business, firstName, what, link string, expires time.Time) (subject, body string) {
	business = strings.TrimSpace(business)
	if business == "" {
		business = "This business"
	}
	subject = business + ": do you want to keep hearing from us?"
	body = hello(firstName) + "\n\n" +
		business + " has " + what + " on its list for news and offers, but has no record of when you agreed to that. " +
		"Kenya's Data Protection Act 2019 asks a business to be able to show that you agreed before it sends you marketing " +
		"or uses your details to show you its ads online (for example on Google).\n\n" +
		"Please choose Yes or No on this page: " + link + "\n\n" +
		"Yes: " + business + " keeps sending you news and offers and may use your email address or phone number, in a scrambled form, to show you its ads. " +
		"No: you get no more marketing from " + business + " and your details are not used for ads. " +
		"If you do not answer, your details are not used for ads.\n\n" +
		"Messages about things you buy or book are not affected. You can stop marketing at any time with the unsubscribe link in any message, " +
		"or by telling " + business + ". The link works until " + expires.Format("2 January 2006") + " and only once.\n\n" +
		"This email was sent once, by MarketFlow on behalf of " + business + "."
	return subject, body
}

// WhatsAppText is the in-window WhatsApp request; its link is a button, never in the text.
func WhatsAppText(business, firstName string, expires time.Time) string {
	return hello(firstName) + "\n\n" + business + " has your number on its list for news and offers but no record of when you agreed. " +
		"Under Kenya's Data Protection Act we need your choice before we keep sending marketing or use your details for our ads online.\n\n" +
		"Tap the button to choose Yes or No. If you do not answer, your details are not used for ads. " +
		"Reply STOP at any time to stop marketing. The button works until " + expires.Format("2 January 2006") + "."
}

// backoff is the wait after the nth failed send: 15 minutes doubled each time, plus up to 20%.
func backoff(n int) time.Duration {
	if n < 1 {
		n = 1
	}
	d := 15 * time.Minute << min(n-1, 6)
	return d + time.Duration(rand.Int64N(int64(d/5)+1))
}

func clip(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}
