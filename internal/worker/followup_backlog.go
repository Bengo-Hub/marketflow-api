package worker

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	entsql "entgo.io/ent/dialect/sql"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/lead"
	"github.com/bengobox/marketflow-api/internal/ent/nurtureenrollment"
)

// The follow-up backlog (owner, 8 December 2026: "trigger the sequences for the other still not
// contacted leads"). New leads are enrolled as they arrive, and the default follow-up never
// messages a lead from before lead response went live. This run is the platform owner's one-off
// for the leads that got nothing: status new, no enrolment, no first reply, a phone or an email,
// not opted out, created in the last sinceDays. A dry run lists them and sends nothing.

const (
	backlogDefaultDays = 30
	backlogMaxDays     = 90
	backlogMaxLeads    = 200
)

// BacklogLead is one lead the run found.
type BacklogLead struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	Source    string    `json:"source"`
	CreatedAt time.Time `json:"created_at"`
	Enrolled  bool      `json:"enrolled"`
}

// BacklogResult is the run's answer.
type BacklogResult struct {
	TenantID string        `json:"tenant_id"`
	DryRun   bool          `json:"dry_run"`
	Since    time.Time     `json:"since"`
	Eligible int           `json:"eligible"`
	Enrolled int           `json:"enrolled"`
	Leads    []BacklogLead `json:"leads"`
}

// FollowUpBacklog finds the tenant's uncontacted leads and, unless dryRun, enrols each in the
// follow-up a new lead of theirs would get. The nurture loop sends the steps on its next tick.
func FollowUpBacklog(ctx context.Context, db *ent.Client, logger *zap.Logger, tenantID uuid.UUID, sinceDays, limit int, dryRun bool, now time.Time) (BacklogResult, error) {
	if sinceDays <= 0 {
		sinceDays = backlogDefaultDays
	}
	sinceDays = min(sinceDays, backlogMaxDays)
	if limit <= 0 || limit > backlogMaxLeads {
		limit = backlogMaxLeads
	}
	since := now.Add(-time.Duration(sinceDays) * 24 * time.Hour)
	out := BacklogResult{TenantID: tenantID.String(), DryRun: dryRun, Since: since, Leads: []BacklogLead{}}

	rows, err := db.Lead.Query().Where(
		lead.TenantID(tenantID), lead.StatusEQ("new"), lead.CreatedAtGTE(since),
		func(s *entsql.Selector) {
			s.Where(entsql.P(func(b *entsql.Builder) {
				b.WriteString("COALESCE(" + s.C(lead.FieldMetadata) + "->>'first_reply_at', '') = ''")
			}))
			e := entsql.Table(nurtureenrollment.Table)
			s.Where(entsql.NotExists(entsql.Select(e.C(nurtureenrollment.FieldID)).From(e).
				Where(entsql.ColumnsEQ(e.C(nurtureenrollment.FieldLeadID), s.C(lead.FieldID)))))
		},
	).Order(ent.Asc(lead.FieldCreatedAt)).Limit(limit).All(ctx)
	if err != nil {
		return out, err
	}
	for _, l := range rows {
		email, phone := "", ""
		if l.Email != nil {
			email = strings.TrimSpace(*l.Email)
		}
		if l.Phone != nil {
			phone = strings.TrimSpace(*l.Phone)
		}
		if email == "" && phone == "" {
			continue
		}
		emailOut, phoneOut, err := contactOptOuts(ctx, db, tenantID, email, phone)
		if err != nil {
			return out, err
		}
		if (email == "" || emailOut) && (phone == "" || phoneOut) {
			continue
		}
		out.Eligible++
		item := BacklogLead{ID: l.ID.String(), Name: leadDisplayName(l), Source: l.Source, CreatedAt: l.CreatedAt}
		if !dryRun {
			ev := leadCreated{TenantID: tenantID, LeadID: l.ID, LeadType: l.LeadType, Source: l.Source}
			if l.FunnelID != nil {
				ev.FunnelID = *l.FunnelID
			}
			ok, err := enrolLeadWith(ctx, db, logger, nil, ev, false, true)
			if err != nil {
				logger.Warn("backlog enrolment failed", zap.String("lead", l.ID.String()), zap.Error(err))
			}
			if ok {
				item.Enrolled = true
				out.Enrolled++
			}
		}
		out.Leads = append(out.Leads, item)
	}
	return out, nil
}

// FollowUpBacklogHandler serves POST /api/v1/admin/leads/follow-up-backlog (platform owner):
// {"tenant_id", "since_days" (30, at most 90), "limit" (at most 200), "dry_run" (default true)}.
func FollowUpBacklogHandler(db *ent.Client, logger *zap.Logger) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			TenantID  string `json:"tenant_id"`
			SinceDays int    `json:"since_days"`
			Limit     int    `json:"limit"`
			DryRun    *bool  `json:"dry_run"`
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "invalid request body"})
			return
		}
		tid, err := uuid.Parse(req.TenantID)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "tenant_id must be a UUID"})
			return
		}
		dry := req.DryRun == nil || *req.DryRun
		res, err := FollowUpBacklog(r.Context(), db, logger, tid, req.SinceDays, req.Limit, dry, time.Now().UTC())
		if err != nil {
			logger.Warn("follow-up backlog failed", zap.Error(err))
			w.WriteHeader(http.StatusInternalServerError)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "the backlog run failed"})
			return
		}
		_ = json.NewEncoder(w).Encode(res)
	}
}
