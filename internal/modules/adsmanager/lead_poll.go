package adsmanager

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"

	entsql "entgo.io/ent/dialect/sql"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/campaign"
	"github.com/bengobox/marketflow-api/internal/integrations/meta"
	"github.com/bengobox/marketflow-api/internal/modules/leads"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
)

// LeadPoll is the backup to the leadgen webhook (decision 279). Every run it takes the lead boosts
// that ran in the last week and, for each:
//   - subscribes the Page to the leadgen webhook if the launch never did (boosts live before the fix);
//   - reads the form's leads since the last read and stores each new one as the webhook would
//     (leads.MetaFormLead, so a lead the webhook also delivers stays one lead).
//
// One pod runs it per period. Calls are bounded by the batch and page caps below.
type LeadPoll struct {
	W        *Worker // tokens, Meta client and logger of the launch worker
	Leads    *leads.Service
	Every    time.Duration
	MaxPages int
}

// KeyLeadPollBatch is the platform setting for the boosts read per run (default 50).
const KeyLeadPollBatch = "ads.meta.lead_poll_batch"

// leadPollLookback is how far back a first read goes, and how long after its end a boost is read.
const leadPollLookback = 7 * 24 * time.Hour

func NewLeadPoll(w *Worker, ls *leads.Service) *LeadPoll {
	return &LeadPoll{W: w, Leads: ls, Every: 15 * time.Minute, MaxPages: 5}
}

// Run polls every Every until ctx ends; claim takes the period for one pod.
func (p *LeadPoll) Run(ctx context.Context, claim func(ctx context.Context, key string, ttl time.Duration) bool) {
	t := time.NewTicker(p.Every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if claim == nil || claim(ctx, "marketflow:meta-lead-poll", p.Every) {
				p.Tick(ctx)
			}
		}
	}
}

// Tick reads each recent lead boost once.
func (p *LeadPoll) Tick(ctx context.Context) {
	batch := 50
	if n, err := strconv.Atoi(strings.TrimSpace(svcconfig.Value(ctx, p.W.DB, uuid.Nil, KeyLeadPollBatch))); err == nil && n >= 1 && n <= 500 {
		batch = n
	}
	cutoff := p.W.Now().UTC().Add(-leadPollLookback).Format(time.RFC3339)
	rows, err := p.W.DB.Campaign.Query().
		Where(campaign.PlatformEQ("meta"), campaign.StatusIn(CampaignActive, CampaignPaused),
			func(s *entsql.Selector) {
				m := s.C(campaign.FieldMetadata)
				s.Where(entsql.ExprP(m + "->'launch'->'plan'->>'objective' = 'OUTCOME_LEADS'"))
				s.Where(entsql.ExprP("COALESCE(" + m + "->'launch'->'state'->>'meta_lead_form_id', '') <> ''"))
				// A daily boost with no end date stores the zero time (year 1): it is polled while it runs.
				s.Where(entsql.P(func(b *entsql.Builder) {
					b.WriteString("(COALESCE(" + m + "->'launch'->'plan'->>'end', '') LIKE '0001-01-01%' OR (" + m + "->'launch'->'plan'->>'end')::timestamptz > ")
					b.Arg(cutoff)
					b.WriteString("::timestamptz)")
				}))
			}).
		Order(ent.Asc(campaign.FieldUpdatedAt)).Limit(batch).All(ctx)
	if err != nil {
		p.W.Logger.Error("lead poll: load boosts", zap.Error(err))
		return
	}
	for _, c := range rows {
		if ctx.Err() != nil {
			return
		}
		if err := p.boost(ctx, c); err != nil {
			p.W.Logger.Warn("lead poll: boost skipped", zap.String("campaign", c.ID.String()), zap.Error(err))
		}
	}
}

func (p *LeadPoll) boost(ctx context.Context, c *ent.Campaign) error {
	l := launchOf(c)
	tok, pageID, err := p.W.token(ctx, c.TenantID, l.Plan.PageConnID, "facebook_page")
	if err != nil {
		return errors.New("the Facebook Page is no longer connected")
	}
	// Every pass, not only until it first works: a Page subscribed before PageWebhookFields grew
	// (2026-12-08) gets the new fields. When every field is on it is two reads and no write.
	if err := p.W.Meta.SubscribePageLeads(ctx, tok, pageID); err != nil {
		l.State.LeadsError = err.Error()
	} else {
		l.State.LeadsSubscribed, l.State.LeadsError = true, ""
	}
	since := l.State.LeadsPolledAt
	if since.IsZero() {
		since = p.W.Now().UTC().Add(-leadPollLookback)
	}
	started := p.W.Now().UTC()
	stored, err := p.read(ctx, c, tok, pageID, l.State.FormID, since)
	if err == nil {
		// A minute of overlap: Meta's created_time is in seconds and the fixed lead id drops repeats.
		l.State.LeadsPolledAt = started.Add(-time.Minute)
	}
	if serr := p.save(ctx, c.ID, l.State); serr != nil {
		return serr
	}
	if stored > 0 {
		p.W.Logger.Info("lead poll: leads the webhook had not delivered", zap.String("campaign", c.ID.String()), zap.Int("leads", stored))
	}
	return err
}

// read stores the form's leads created after since; it returns how many were new.
func (p *LeadPoll) read(ctx context.Context, c *ent.Campaign, tok, pageID, formID string, since time.Time) (int, error) {
	stored, after := 0, ""
	for page := 0; page < p.MaxPages; page++ {
		got, next, err := p.W.Meta.FormLeads(ctx, tok, formID, since, after)
		if err != nil {
			return stored, err
		}
		for _, fl := range got {
			if p.store(ctx, c, pageID, formID, fl) {
				stored++
			}
		}
		if next == "" {
			return stored, nil
		}
		after = next
	}
	return stored, nil
}

// save writes only the poll's own fields into metadata.launch.state, so a pause or resume saved at
// the same moment keeps its changes. Live boosts only: the launch worker owns launching ones.
func (p *LeadPoll) save(ctx context.Context, id uuid.UUID, st State) error {
	b, err := json.Marshal(map[string]any{"leads_subscribed": st.LeadsSubscribed,
		"leads_subscribe_error": st.LeadsError, "leads_polled_at": st.LeadsPolledAt})
	if err != nil {
		return err
	}
	_, err = p.W.DB.ExecContext(ctx, `UPDATE campaigns SET metadata = jsonb_set(metadata, '{launch,state}',
		COALESCE(metadata->'launch'->'state', '{}'::jsonb) || $2::jsonb) WHERE id = $1 AND metadata ? 'launch'`, id, string(b))
	return err
}

func (p *LeadPoll) store(ctx context.Context, c *ent.Campaign, pageID, formID string, fl meta.FormLead) bool {
	in := leads.MetaFormLead(c.TenantID, fl.ID, formID, pageID, fl.AdID, fl.CampaignID, "meta_form_poll")
	id := c.ID
	in.CampaignID = &id
	if c.CreativeVersionID != nil {
		in.Metadata["creative_version_id"] = c.CreativeVersionID.String()
	}
	if _, err := p.Leads.Create(ctx, in); err != nil {
		if !errors.Is(err, leads.ErrDuplicateLead) {
			p.W.Logger.Warn("lead poll: lead not stored", zap.String("campaign", c.ID.String()), zap.Error(err))
		}
		return false
	}
	return true
}
