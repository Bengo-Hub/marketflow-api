package videoshare

import (
	"context"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/creativeasset"
	"github.com/bengobox/marketflow-api/internal/ent/creativeshare"
	"github.com/bengobox/marketflow-api/internal/ent/creativeversion"
	"github.com/bengobox/marketflow-api/internal/ent/tenant"
	"github.com/bengobox/marketflow-api/internal/platform/postcaption"
)

// Sides of a share as the caller sees it.
const (
	SideSource = "source" // the caller owns the video
	SideTarget = "target" // the caller may post it
)

// VideoView is the shared video: what the target sees and posts, read only.
type VideoView struct {
	VersionID  string `json:"version_id"`
	AssetID    string `json:"asset_id"`
	Kind       string `json:"kind"`
	Title      string `json:"title"`
	Words      string `json:"words,omitempty"`
	URL        string `json:"url"`
	DurationMS int    `json:"duration_ms"`
	Width      int    `json:"width"`
	Height     int    `json:"height"`
}

// View is one share, request, offer or share code.
type View struct {
	ID        string `json:"id"`
	Direction string `json:"direction"`
	Status    string `json:"status"`
	// Side is the caller's side: source (its video) or target (it may post it).
	Side string `json:"side"`
	// Source and Target are the businesses' names; Target is empty on a share code.
	Source string     `json:"source"`
	Target string     `json:"target,omitempty"`
	Video  *VideoView `json:"video,omitempty"`
	Note   string     `json:"note,omitempty"`
	// Code is a share code, shown to its source only.
	Code string `json:"code,omitempty"`
	// NeedsVideo: a request by username; the source picks the video when approving.
	NeedsVideo bool `json:"needs_video"`
	// CanDecide: the caller answers this pending one (approve or decline). CanRevoke: the caller
	// can stop it (cancel, revoke or close).
	CanDecide   bool       `json:"can_decide"`
	CanRevoke   bool       `json:"can_revoke"`
	RequestedBy string     `json:"requested_by,omitempty"`
	CreatedAt   time.Time  `json:"created_at"`
	DecidedAt   *time.Time `json:"decided_at,omitempty"`
	EndedAt     *time.Time `json:"ended_at,omitempty"`
	ExpiresAt   *time.Time `json:"expires_at,omitempty"`
	EndReason   string     `json:"end_reason,omitempty"`
}

// liveStatuses are the states a list shows by default.
var liveStatuses = []string{StatusPending, StatusActive, StatusOpen}

// List is the caller's shares on one side: received (it may post them, or is asked to accept),
// or given (its own videos, requests to answer and share codes). state is live (default), past
// or all. The first 100, newest first; the Studio pages with ListPage.
func (s *Service) List(ctx context.Context, tid uuid.UUID, side, state string) ([]View, error) {
	out, _, err := s.ListPage(ctx, tid, side, state, ShareFilter{}, 100, 0)
	return out, err
}

// ShareFilter narrows a share list (owner, 2026-12-01: filters and pagination on every Studio
// tab). Status is one share status (pending, active, open, ...); Q matches the other business's
// name or a share code, any case.
type ShareFilter struct {
	Status, Q string
}

// ListPage is List one page at a time, with the total, served by the (side tenant, status,
// created_at) indexes.
func (s *Service) ListPage(ctx context.Context, tid uuid.UUID, side, state string, f ShareFilter, limit, offset int) ([]View, int, error) {
	q := s.DB.CreativeShare.Query()
	mine, other := creativeshare.TargetTenantID(tid), creativeshare.SourceTenantIDIn
	if side == SideSource || side == "given" {
		mine, other = creativeshare.SourceTenantID(tid), creativeshare.TargetTenantIDIn
	}
	q = q.Where(mine)
	switch state {
	case "past":
		q = q.Where(creativeshare.StatusNotIn(liveStatuses...))
	case "all":
	default:
		q = q.Where(creativeshare.StatusIn(liveStatuses...))
	}
	if f.Status != "" {
		q = q.Where(creativeshare.Status(f.Status))
	}
	if text := strings.TrimSpace(f.Q); text != "" {
		// The other side by name (looked up first, at most 200 businesses), or a share code.
		ids, err := s.DB.Tenant.Query().Where(tenant.NameContainsFold(text)).Limit(200).IDs(ctx)
		if err != nil {
			return nil, 0, err
		}
		q = q.Where(creativeshare.Or(other(ids...), creativeshare.CodeEqualFold(text)))
	}
	total, err := q.Clone().Count(ctx)
	if err != nil {
		return nil, 0, err
	}
	rows, err := q.Order(ent.Desc(creativeshare.FieldCreatedAt), ent.Desc(creativeshare.FieldID)).Limit(limit).Offset(offset).All(ctx)
	if err != nil {
		return nil, 0, err
	}
	out, err := s.views(ctx, tid, rows)
	return out, total, err
}

// Get is one share the caller is a party of.
func (s *Service) Get(ctx context.Context, tid, id uuid.UUID) (*View, error) {
	sh, err := s.party(ctx, tid, id)
	if err != nil {
		return nil, err
	}
	out, err := s.views(ctx, tid, []*ent.CreativeShare{sh})
	if err != nil {
		return nil, err
	}
	return &out[0], nil
}

// ViewOf is the caller's view of one share row.
func (s *Service) ViewOf(ctx context.Context, tid uuid.UUID, sh *ent.CreativeShare) (*View, error) {
	out, err := s.views(ctx, tid, []*ent.CreativeShare{sh})
	if err != nil {
		return nil, err
	}
	return &out[0], nil
}

func (s *Service) views(ctx context.Context, tid uuid.UUID, rows []*ent.CreativeShare) ([]View, error) {
	tenantIDs := map[uuid.UUID]bool{}
	versionIDs := map[uuid.UUID]bool{}
	for _, r := range rows {
		tenantIDs[r.SourceTenantID] = true
		if r.TargetTenantID != nil {
			tenantIDs[*r.TargetTenantID] = true
		}
		if r.VersionID != nil {
			versionIDs[*r.VersionID] = true
		}
	}
	names := map[uuid.UUID]string{}
	if len(tenantIDs) > 0 {
		ts, err := s.DB.Tenant.Query().Where(tenant.IDIn(keys(tenantIDs)...)).All(ctx)
		if err != nil {
			return nil, err
		}
		for _, t := range ts {
			names[t.ID] = t.Name
		}
	}
	videos, err := s.videos(ctx, keys(versionIDs))
	if err != nil {
		return nil, err
	}
	now := s.now()
	out := make([]View, 0, len(rows))
	for _, r := range rows {
		side := SideTarget
		if r.SourceTenantID == tid {
			side = SideSource
		}
		v := View{ID: r.ID.String(), Direction: r.Direction, Status: r.Status, Side: side, Source: names[r.SourceTenantID],
			Note: r.Note, CreatedAt: r.CreatedAt, DecidedAt: r.DecidedAt, EndedAt: r.EndedAt, ExpiresAt: r.ExpiresAt,
			EndReason: r.EndReason, NeedsVideo: r.Status == StatusPending && r.VersionID == nil}
		if r.TargetTenantID != nil {
			v.Target = names[*r.TargetTenantID]
		}
		pendingLive := r.Status == StatusPending && (r.ExpiresAt == nil || r.ExpiresAt.After(now))
		if side == SideSource && r.Code != nil {
			v.Code = *r.Code
		}
		if asker(r) == tid {
			v.RequestedBy = r.RequestedBy
		}
		// The source sees its own video; the target sees it once shared, or when it is offered.
		if r.VersionID != nil && (side == SideSource || r.Status == StatusActive || (r.Direction == DirOffer && pendingLive)) {
			if vv, ok := videos[*r.VersionID]; ok {
				vv := vv
				v.Video = &vv
			}
		}
		v.CanDecide = pendingLive && decider(r) == tid
		v.CanRevoke = r.Status == StatusActive || r.Status == StatusPending || (r.Status == StatusOpen && side == SideSource)
		out = append(out, v)
	}
	return out, nil
}

// videos reads the versions' titles, words and live video files (any tenant: the callers pass
// only versions of shares the caller is a party of).
func (s *Service) videos(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]VideoView, error) {
	out := map[uuid.UUID]VideoView{}
	if len(ids) == 0 {
		return out, nil
	}
	vs, err := s.DB.CreativeVersion.Query().Where(creativeversion.IDIn(ids...)).WithBrief().
		WithAssets(func(q *ent.CreativeAssetQuery) {
			q.Where(creativeasset.KindEQ("video"), creativeasset.PurgedAtIsNil()).Order(ent.Desc(creativeasset.FieldCreatedAt))
		}).All(ctx)
	if err != nil {
		return nil, err
	}
	for _, v := range vs {
		if len(v.Edges.Assets) == 0 {
			continue
		}
		a := v.Edges.Assets[0]
		title := ""
		if v.Edges.Brief != nil {
			title = v.Edges.Brief.Title
		}
		out[v.ID] = VideoView{VersionID: v.ID.String(), AssetID: a.ID.String(), Kind: v.Kind, Title: title,
			Words: postcaption.Words(v.Copy), URL: a.URL, DurationMS: a.DurationMs, Width: a.Width, Height: a.Height}
	}
	return out, nil
}

// Shareable lists the business's own approved videos whose files are kept, newest first (the
// picker for an offer, a share code or an approval).
func (s *Service) Shareable(ctx context.Context, tid uuid.UUID) ([]VideoView, error) {
	ids, err := s.DB.CreativeVersion.Query().
		Where(creativeversion.TenantID(tid), creativeversion.StatusEQ("approved"), creativeversion.KindIn(videoKinds...),
			creativeversion.HasAssetsWith(creativeasset.KindEQ("video"), creativeasset.PurgedAtIsNil())).
		Order(ent.Desc(creativeversion.FieldApprovedAt)).Limit(50).IDs(ctx)
	if err != nil {
		return nil, err
	}
	m, err := s.videos(ctx, ids)
	if err != nil {
		return nil, err
	}
	out := make([]VideoView, 0, len(ids))
	for _, id := range ids {
		if v, ok := m[id]; ok {
			out = append(out, v)
		}
	}
	return out, nil
}

func keys(m map[uuid.UUID]bool) []uuid.UUID {
	out := make([]uuid.UUID, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
