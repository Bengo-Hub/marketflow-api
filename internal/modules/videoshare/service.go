package videoshare

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/auditlog"
	"github.com/bengobox/marketflow-api/internal/ent/creativeasset"
	"github.com/bengobox/marketflow-api/internal/ent/creativeshare"
	"github.com/bengobox/marketflow-api/internal/ent/creativeversion"
	"github.com/bengobox/marketflow-api/internal/ent/tenant"
	"github.com/bengobox/marketflow-api/internal/modules/audit"
	"github.com/bengobox/marketflow-api/internal/modules/rbac"
	"github.com/bengobox/marketflow-api/internal/notifications"
)

// Errors the handler maps to answers.
var (
	// ErrNotAvailable answers an unknown username or code, the caller's own business, a business
	// with sharing off, a pair the platform does not allow and a plan without the feature alike,
	// so nobody can find out which businesses exist by asking.
	// The text names the rule, because a right username was refused and read as a wrong one (owner,
	// 2027-01-01).
	ErrNotAvailable = errors.New("This username or share code is not open to your business. Businesses can share videos only with others of a similar kind, for example two Forever Living distributors. Check the spelling, or ask that business whether its video sharing is on")
	// ErrNoType answers every refusal of a business that has not said what kind it is, whoever it named.
	ErrNoType      = errors.New("Your type of business is still \"Other business\", so MarketFlow cannot tell which businesses are like yours. Choose your type under Settings, Public profile, then ask again")
	ErrOff         = errors.New("sharing videos between businesses is not switched on for your business")
	ErrRateLimited = errors.New("too many share requests today; try again tomorrow")
	ErrTooPending  = errors.New("too many share requests are waiting for an answer; wait for one or cancel it first")
	ErrInvalid     = errors.New("invalid request")
	ErrConflict    = errors.New("conflict")
	ErrWrongSide   = errors.New("the other business decides this one")
)

// Audit events. The asking side and the other side get their own event, so the daily limit
// counts only what a business asked for itself.
const (
	EvRequested       = "creative.share_requested"
	EvRequestReceived = "creative.share_request_received"
	EvOffered         = "creative.share_offered"
	EvOfferReceived   = "creative.share_offer_received"
	EvRefused         = "creative.share_request_refused"
	EvCodeMade        = "creative.share_code_made"
	EvApproved        = "creative.share_approved"
	EvDeclined        = "creative.share_declined"
	EvCancelled       = "creative.share_cancelled"
	EvRevoked         = "creative.share_revoked"
	EvEnded           = "creative.share_ended"
)

// asked are the events a business's daily limit counts.
var asked = []string{EvRequested, EvOffered, EvCodeMade, EvRefused}

// Sender sends one notification (notifications.Client).
type Sender interface {
	Send(ctx context.Context, tenantID string, msg notifications.Message) error
}

// Service runs the share requests, decisions and the hourly sweep.
type Service struct {
	DB     *ent.Client
	Logger *zap.Logger
	// Notify emails the other side's admins; nil sends nothing (the Studio cards still show).
	Notify Sender
	// AppURL is the portal base for links in emails.
	AppURL string
	// HasFeature reads a plan feature (subscriptions-api, demo bypass included); nil allows all.
	HasFeature func(ctx context.Context, tenantID uuid.UUID, code string) bool
	// PolicyFor replaces the service_config policy (tests); nil reads LoadPolicy.
	PolicyFor func(ctx context.Context, tenantID uuid.UUID) Policy
	Now       func() time.Time
}

// Policy is the sharing policy for one business.
func (s *Service) Policy(ctx context.Context, tenantID uuid.UUID) Policy {
	if s.PolicyFor != nil {
		return s.PolicyFor(ctx, tenantID)
	}
	return LoadPolicy(ctx, s.DB, tenantID)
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

// videoKinds are the version kinds that are videos: a motion poster and a video ad.
var videoKinds = []string{"video", "video_ad"}

// shareableVideo is the source's approved video version with its live file.
func (s *Service) shareableVideo(ctx context.Context, source, versionID uuid.UUID) (*ent.CreativeVersion, *ent.CreativeAsset, error) {
	v, err := s.DB.CreativeVersion.Query().
		Where(creativeversion.ID(versionID), creativeversion.TenantID(source), creativeversion.StatusEQ("approved"),
			creativeversion.KindIn(videoKinds...)).
		Only(ctx)
	if err != nil {
		return nil, nil, err
	}
	a, err := s.DB.CreativeAsset.Query().
		Where(creativeasset.VersionID(v.ID), creativeasset.TenantID(source), creativeasset.KindEQ("video"), creativeasset.PurgedAtIsNil()).
		Order(ent.Desc(creativeasset.FieldCreatedAt)).
		First(ctx)
	if err != nil {
		return nil, nil, err
	}
	return v, a, nil
}

// codeAlphabet leaves out 0, O, 1 and I, which people misread.
const codeAlphabet = "23456789ABCDEFGHJKLMNPQRSTUVWXYZ"

// newCode is a share code such as VS-7KQ4-X9PM (40 random bits).
func newCode() (string, error) {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	out := make([]byte, 8)
	for i, x := range b {
		out[i] = codeAlphabet[int(x)%len(codeAlphabet)]
	}
	return "VS-" + string(out[:4]) + "-" + string(out[4:]), nil
}

// asCode returns the canonical share code when s is one ("vs 7kq4x9pm" and "VS-7KQ4-X9PM" alike).
func asCode(s string) (string, bool) {
	c := strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z':
			return r - 'a' + 'A'
		case r == '-' || r == ' ' || r == '_':
			return -1
		}
		return r
	}, strings.TrimSpace(s))
	if len(c) != 10 || !strings.HasPrefix(c, "VS") {
		return "", false
	}
	for _, r := range c[2:] {
		if !strings.ContainsRune(codeAlphabet, r) {
			return "", false
		}
	}
	return "VS-" + c[2:6] + "-" + c[6:], true
}

// allowed checks the platform's rules for a source and target pair: both have sharing on, the
// pair is allowed and both plans include the feature.
func (s *Service) allowed(ctx context.Context, src, dst *ent.Tenant) bool {
	if src == nil || dst == nil || src.ID == dst.ID || src.Status != "active" || dst.Status != "active" {
		return false
	}
	ps, pt := s.Policy(ctx, src.ID), s.Policy(ctx, dst.ID)
	if !ps.Enabled || !pt.Enabled || !ps.PairAllowed(src, dst) {
		return false
	}
	if f := ps.RequiredFeature; f != "" && s.HasFeature != nil {
		return s.HasFeature(ctx, src.ID, f) && s.HasFeature(ctx, dst.ID, f)
	}
	return true
}

// checkLimits applies the asking business's daily limit and its pending cap.
func (s *Service) checkLimits(ctx context.Context, asker uuid.UUID, p Policy, pending bool) error {
	n, err := s.DB.AuditLog.Query().
		Where(auditlog.TenantID(asker), auditlog.EventIn(asked...), auditlog.OccurredAtGT(s.now().Add(-24*time.Hour))).
		Count(ctx)
	if err != nil {
		return err
	}
	if n >= p.RequestsPerDay {
		return ErrRateLimited
	}
	if !pending {
		return nil
	}
	waiting, err := s.DB.CreativeShare.Query().
		Where(creativeshare.StatusEQ(StatusPending), creativeshare.Or(
			creativeshare.And(creativeshare.DirectionIn(DirRequest, DirCode), creativeshare.TargetTenantID(asker)),
			creativeshare.And(creativeshare.DirectionEQ(DirOffer), creativeshare.SourceTenantID(asker)),
		)).Count(ctx)
	if err != nil {
		return err
	}
	if waiting >= p.MaxPending {
		return ErrTooPending
	}
	return nil
}

func (s *Service) tenantBySlug(ctx context.Context, slug string) *ent.Tenant {
	slug = strings.ToLower(strings.TrimSpace(slug))
	if slug == "" || len(slug) > 100 {
		return nil
	}
	t, err := s.DB.Tenant.Query().Where(tenant.Slug(slug)).Only(ctx)
	if err != nil {
		return nil
	}
	return t
}

func (s *Service) refuse(ctx context.Context, p Policy, asker *ent.Tenant, what string) error {
	audit.Tenant(ctx, s.DB, s.log(), asker.ID, EvRefused, "creative_share", nil, map[string]any{"asked_for": what})
	if p.Mode == ModeSimilar && !typed(asker.BusinessType) {
		return ErrNoType
	}
	return ErrNotAvailable
}

func cleanNote(n string) string {
	n = strings.TrimSpace(n)
	if r := []rune(n); len(r) > 500 {
		n = string(r[:500])
	}
	return n
}

// Request is the target's admin asking for a video, naming the source by its username (slug) or
// a share code the source gave. A code names one video; a username leaves the video to the
// source, who picks it when approving. Unknown names and refusals answer ErrNotAvailable alike.
func (s *Service) Request(ctx context.Context, target uuid.UUID, business, note string) (*ent.CreativeShare, error) {
	p := s.Policy(ctx, target)
	if !p.Enabled {
		return nil, ErrOff
	}
	if err := s.checkLimits(ctx, target, p, true); err != nil {
		return nil, err
	}
	dst, err := s.DB.Tenant.Get(ctx, target)
	if err != nil {
		return nil, err
	}
	business = strings.TrimSpace(business)
	var src *ent.Tenant
	var version *uuid.UUID
	var codeRow *ent.CreativeShare
	if code, ok := asCode(business); ok {
		codeRow, err = s.DB.CreativeShare.Query().
			Where(creativeshare.Code(code), creativeshare.DirectionEQ(DirCode), creativeshare.StatusEQ(StatusOpen),
				creativeshare.ExpiresAtGT(s.now())).
			Only(ctx)
		if err != nil {
			return nil, s.refuse(ctx, p, dst, "code")
		}
		src, _ = s.DB.Tenant.Get(ctx, codeRow.SourceTenantID)
		version = codeRow.VersionID
	} else {
		src = s.tenantBySlug(ctx, business)
	}
	if src == nil || !s.allowed(ctx, src, dst) {
		return nil, s.refuse(ctx, p, dst, business)
	}
	if version != nil {
		if _, _, err := s.shareableVideo(ctx, src.ID, *version); err != nil {
			return nil, s.refuse(ctx, p, dst, business)
		}
	}
	// One open request or share per video (or per business, for a request by username).
	dup := s.DB.CreativeShare.Query().Where(creativeshare.SourceTenantID(src.ID), creativeshare.TargetTenantID(target),
		creativeshare.StatusIn(StatusPending, StatusActive))
	if version != nil {
		dup = dup.Where(creativeshare.VersionID(*version))
	} else {
		dup = dup.Where(creativeshare.VersionIDIsNil(), creativeshare.StatusEQ(StatusPending))
	}
	if exists, err := dup.Exist(ctx); err != nil {
		return nil, err
	} else if exists {
		return nil, fmt.Errorf("%w: you already asked %s for this; it is waiting or already shared", ErrConflict, src.Name)
	}
	dir := DirRequest
	c := s.DB.CreativeShare.Create().
		SetSourceTenantID(src.ID).SetTargetTenantID(target).SetStatus(StatusPending).
		SetNote(cleanNote(note)).SetRequestedBy(audit.Actor(ctx)).
		SetExpiresAt(s.now().Add(time.Duration(p.PendingDays) * 24 * time.Hour)).
		SetNillableVersionID(version)
	if codeRow != nil {
		dir = DirCode
		c.SetCodeID(codeRow.ID)
	}
	row, err := c.SetDirection(dir).Save(ctx)
	if ent.IsConstraintError(err) {
		return nil, fmt.Errorf("%w: this video is already shared with your business or waiting", ErrConflict)
	}
	if err != nil {
		return nil, err
	}
	audit.Tenant(ctx, s.DB, s.log(), target, EvRequested, "creative_share", &row.ID, map[string]any{"from": src.Name, "by_code": codeRow != nil})
	audit.Tenant(ctx, s.DB, s.log(), src.ID, EvRequestReceived, "creative_share", &row.ID, map[string]any{"by": dst.Name})
	s.tellAdmins(ctx, src, "share-request-"+row.ID.String(),
		dst.Name+" asks to post one of your videos",
		fmt.Sprintf("%s asked to post one of your approved Studio videos on its own pages.%s\n\nThey would see and post that one video only. They cannot change it, boost it or see anything else of yours, and you can stop the share at any time.\n\nApprove or decline it in your Studio: %s",
			dst.Name, quoted(note), s.studioURL(src, "requests")))
	return row, nil
}

func quoted(note string) string {
	if n := cleanNote(note); n != "" {
		return "\n\nTheir note: \"" + n + "\""
	}
	return ""
}

// Offer is the source's admin offering one approved video to a business named by its username.
func (s *Service) Offer(ctx context.Context, source, versionID uuid.UUID, business, note string) (*ent.CreativeShare, error) {
	p := s.Policy(ctx, source)
	if !p.Enabled {
		return nil, ErrOff
	}
	if _, _, err := s.shareableVideo(ctx, source, versionID); err != nil {
		if ent.IsNotFound(err) {
			return nil, fmt.Errorf("%w: only an approved video whose file is still kept can be shared", ErrInvalid)
		}
		return nil, err
	}
	if err := s.checkLimits(ctx, source, p, true); err != nil {
		return nil, err
	}
	src, err := s.DB.Tenant.Get(ctx, source)
	if err != nil {
		return nil, err
	}
	dst := s.tenantBySlug(ctx, business)
	if dst == nil || !s.allowed(ctx, src, dst) {
		return nil, s.refuse(ctx, p, src, business)
	}
	row, err := s.DB.CreativeShare.Create().
		SetSourceTenantID(source).SetTargetTenantID(dst.ID).SetVersionID(versionID).
		SetDirection(DirOffer).SetStatus(StatusPending).SetNote(cleanNote(note)).SetRequestedBy(audit.Actor(ctx)).
		SetExpiresAt(s.now().Add(time.Duration(p.PendingDays) * 24 * time.Hour)).
		Save(ctx)
	if ent.IsConstraintError(err) {
		return nil, fmt.Errorf("%w: this video is already shared with %s or waiting for them", ErrConflict, dst.Name)
	}
	if err != nil {
		return nil, err
	}
	audit.Tenant(ctx, s.DB, s.log(), source, EvOffered, "creative_share", &row.ID, map[string]any{"to": dst.Name, "version_id": versionID.String()})
	audit.Tenant(ctx, s.DB, s.log(), dst.ID, EvOfferReceived, "creative_share", &row.ID, map[string]any{"from": src.Name})
	s.tellAdmins(ctx, dst, "share-offer-"+row.ID.String(),
		src.Name+" offers you a video to post",
		fmt.Sprintf("%s offered your business one of its approved videos to post on your own pages.%s\n\nAccept or decline it in your Studio: %s",
			src.Name, quoted(note), s.studioURL(dst, "shared")))
	return row, nil
}

// MakeCode makes a share code for one approved video. Each business that enters it sends a
// request the source still approves; the code works for CodeDays.
func (s *Service) MakeCode(ctx context.Context, source, versionID uuid.UUID) (*ent.CreativeShare, error) {
	p := s.Policy(ctx, source)
	if !p.Enabled {
		return nil, ErrOff
	}
	if _, _, err := s.shareableVideo(ctx, source, versionID); err != nil {
		if ent.IsNotFound(err) {
			return nil, fmt.Errorf("%w: only an approved video whose file is still kept can be shared", ErrInvalid)
		}
		return nil, err
	}
	if err := s.checkLimits(ctx, source, p, false); err != nil {
		return nil, err
	}
	for attempt := 0; attempt < 3; attempt++ {
		code, err := newCode()
		if err != nil {
			return nil, err
		}
		row, err := s.DB.CreativeShare.Create().
			SetSourceTenantID(source).SetVersionID(versionID).SetDirection(DirCode).SetStatus(StatusOpen).
			SetCode(code).SetRequestedBy(audit.Actor(ctx)).
			SetExpiresAt(s.now().Add(time.Duration(p.CodeDays) * 24 * time.Hour)).
			Save(ctx)
		if ent.IsConstraintError(err) {
			continue // the same code twice: draw again
		}
		if err != nil {
			return nil, err
		}
		audit.Tenant(ctx, s.DB, s.log(), source, EvCodeMade, "creative_share", &row.ID, map[string]any{"version_id": versionID.String()})
		return row, nil
	}
	return nil, errors.New("could not make a share code; try again")
}

// party loads a share the tenant is a party of; any other share is not found.
func (s *Service) party(ctx context.Context, tid, id uuid.UUID) (*ent.CreativeShare, error) {
	return s.DB.CreativeShare.Query().
		Where(creativeshare.ID(id), creativeshare.Or(creativeshare.SourceTenantID(tid), creativeshare.TargetTenantID(tid))).
		Only(ctx)
}

// decider is the tenant that answers a pending share: the source for a request, the target for
// an offer.
func decider(sh *ent.CreativeShare) uuid.UUID {
	if sh.Direction == DirOffer && sh.TargetTenantID != nil {
		return *sh.TargetTenantID
	}
	return sh.SourceTenantID
}

// asker is the other side.
func asker(sh *ent.CreativeShare) uuid.UUID {
	if sh.Direction == DirOffer || sh.TargetTenantID == nil {
		return sh.SourceTenantID
	}
	return *sh.TargetTenantID
}

// Approve answers a pending share yes. For a request by username the source names the video
// (versionID). The share then lasts ShareDays, and the video's file is kept while it does.
func (s *Service) Approve(ctx context.Context, tid, id uuid.UUID, versionID *uuid.UUID) (*ent.CreativeShare, error) {
	sh, err := s.party(ctx, tid, id)
	if err != nil {
		return nil, err
	}
	if sh.Status != StatusPending || (sh.ExpiresAt != nil && !sh.ExpiresAt.After(s.now())) {
		return nil, fmt.Errorf("%w: this request is no longer waiting", ErrConflict)
	}
	if decider(sh) != tid {
		return nil, ErrWrongSide
	}
	src, err := s.DB.Tenant.Get(ctx, sh.SourceTenantID)
	if err != nil {
		return nil, err
	}
	dst, err := s.DB.Tenant.Get(ctx, *sh.TargetTenantID)
	if err != nil {
		return nil, err
	}
	if !s.allowed(ctx, src, dst) {
		return nil, fmt.Errorf("%w: sharing between these businesses is not allowed any more", ErrConflict)
	}
	vid := sh.VersionID
	if vid == nil {
		if versionID == nil {
			return nil, fmt.Errorf("%w: pick the video to share", ErrInvalid)
		}
		vid = versionID
	}
	_, asset, err := s.shareableVideo(ctx, sh.SourceTenantID, *vid)
	if ent.IsNotFound(err) {
		return nil, fmt.Errorf("%w: the video is not approved or its file is no longer kept", ErrInvalid)
	}
	if err != nil {
		return nil, err
	}
	p := s.Policy(ctx, sh.SourceTenantID)
	now := s.now()
	n, err := s.DB.CreativeShare.Update().
		Where(creativeshare.ID(sh.ID), creativeshare.StatusEQ(StatusPending)).
		SetStatus(StatusActive).SetVersionID(*vid).SetAssetID(asset.ID).
		SetDecidedBy(audit.Actor(ctx)).SetDecidedAt(now).
		SetExpiresAt(now.Add(time.Duration(p.ShareDays) * 24 * time.Hour)).
		Save(ctx)
	if ent.IsConstraintError(err) {
		return nil, fmt.Errorf("%w: this video is already shared with %s", ErrConflict, dst.Name)
	}
	if err != nil {
		return nil, err
	}
	if n == 0 {
		return nil, fmt.Errorf("%w: this request was answered already", ErrConflict)
	}
	// A posted video counting down to removal is kept while the share lasts; the after-use
	// check starts its countdown again once the share ends.
	_ = s.DB.CreativeAsset.Update().Where(creativeasset.ID(asset.ID), creativeasset.PurgedAtIsNil()).ClearExpiresAt().Exec(ctx)
	sh, err = s.DB.CreativeShare.Get(ctx, sh.ID)
	if err != nil {
		return nil, err
	}
	pay := map[string]any{"source": src.Name, "target": dst.Name, "version_id": vid.String(), "until": sh.ExpiresAt.Format(time.RFC3339)}
	audit.Tenant(ctx, s.DB, s.log(), src.ID, EvApproved, "creative_share", &sh.ID, pay)
	audit.Tenant(ctx, s.DB, s.log(), dst.ID, EvApproved, "creative_share", &sh.ID, pay)
	if sh.Direction == DirOffer {
		s.tellAdmins(ctx, src, "share-accepted-"+sh.ID.String(), dst.Name+" accepted your video",
			fmt.Sprintf("%s accepted the video you offered and can now post it on its own pages until %s. You can stop the share at any time in your Studio: %s",
				dst.Name, day(*sh.ExpiresAt), s.studioURL(src, "shared")))
	} else {
		s.tellAdmins(ctx, dst, "share-approved-"+sh.ID.String(), src.Name+" shared a video with you",
			fmt.Sprintf("%s approved your request. The video is in your Studio under Shared with you, ready to post on your own pages until %s: %s",
				src.Name, day(*sh.ExpiresAt), s.studioURL(dst, "shared")))
	}
	return sh, nil
}

func day(t time.Time) string { return t.Format("2 January 2006") }

// Decline answers a pending share no.
func (s *Service) Decline(ctx context.Context, tid, id uuid.UUID) (*ent.CreativeShare, error) {
	sh, err := s.party(ctx, tid, id)
	if err != nil {
		return nil, err
	}
	if sh.Status != StatusPending {
		return nil, fmt.Errorf("%w: this request is no longer waiting", ErrConflict)
	}
	if decider(sh) != tid {
		return nil, ErrWrongSide
	}
	return s.close(ctx, sh, StatusDeclined, "")
}

// Revoke ends a share from either side: an active share is revoked (posts not started yet are
// cancelled, published posts stay), the asker cancels a waiting request or offer and the decider
// declines it, and the source closes a share code.
func (s *Service) Revoke(ctx context.Context, tid, id uuid.UUID) (*ent.CreativeShare, error) {
	sh, err := s.party(ctx, tid, id)
	if err != nil {
		return nil, err
	}
	switch sh.Status {
	case StatusActive:
		return s.close(ctx, sh, StatusRevoked, "")
	case StatusPending:
		if decider(sh) == tid {
			return s.close(ctx, sh, StatusDeclined, "")
		}
		return s.close(ctx, sh, StatusCancelled, "")
	case StatusOpen:
		return s.close(ctx, sh, StatusClosed, "")
	}
	return nil, fmt.Errorf("%w: this share has ended already", ErrConflict)
}

// close moves a share to a final state (conditional on its current one), stops waiting posts of
// an active share, audits both sides and tells the other side.
func (s *Service) close(ctx context.Context, sh *ent.CreativeShare, status, reason string) (*ent.CreativeShare, error) {
	now := s.now()
	u := s.DB.CreativeShare.Update().Where(creativeshare.ID(sh.ID), creativeshare.StatusEQ(sh.Status)).SetStatus(status)
	switch status {
	case StatusDeclined:
		u.SetDecidedBy(audit.Actor(ctx)).SetDecidedAt(now)
	default:
		u.SetEndedBy(audit.Actor(ctx)).SetEndedAt(now)
	}
	if reason != "" {
		u.SetEndReason(reason)
	}
	n, err := u.Save(ctx)
	if err != nil {
		return nil, err
	}
	if n == 0 {
		return nil, fmt.Errorf("%w: this share changed meanwhile; reload", ErrConflict)
	}
	wasActive := sh.Status == StatusActive
	stopped := 0
	if wasActive {
		stopped = stopWaitingPosts(ctx, s.DB, sh, "the business that shared this video stopped sharing it, so this post was not made")
	}
	out, err := s.DB.CreativeShare.Get(ctx, sh.ID)
	if err != nil {
		return nil, err
	}
	event := map[string]string{StatusDeclined: EvDeclined, StatusCancelled: EvCancelled, StatusRevoked: EvRevoked,
		StatusEnded: EvEnded, StatusExpired: EvEnded, StatusClosed: EvCancelled}[status]
	pay := map[string]any{"status": status, "waiting_posts_cancelled": stopped}
	if reason != "" {
		pay["reason"] = reason
	}
	audit.Tenant(ctx, s.DB, s.log(), sh.SourceTenantID, event, "creative_share", &sh.ID, pay)
	if sh.TargetTenantID != nil {
		audit.Tenant(ctx, s.DB, s.log(), *sh.TargetTenantID, event, "creative_share", &sh.ID, pay)
	}
	s.tellClosed(ctx, sh, status, reason)
	return out, nil
}

// tellClosed emails the side that did not act (both sides for a system end).
func (s *Service) tellClosed(ctx context.Context, sh *ent.CreativeShare, status, reason string) {
	if sh.TargetTenantID == nil || status == StatusClosed {
		return
	}
	src, err1 := s.DB.Tenant.Get(ctx, sh.SourceTenantID)
	dst, err2 := s.DB.Tenant.Get(ctx, *sh.TargetTenantID)
	if err1 != nil || err2 != nil {
		return
	}
	key := "share-" + status + "-" + sh.ID.String()
	switch status {
	case StatusDeclined:
		to, by := s.tenantOf(asker(sh), src, dst), s.tenantOf(decider(sh), src, dst)
		s.tellAdmins(ctx, to, key, by.Name+" declined the video share",
			fmt.Sprintf("%s declined the video share you sent. Nothing was shared.", by.Name))
	case StatusCancelled:
		to, by := s.tenantOf(decider(sh), src, dst), s.tenantOf(asker(sh), src, dst)
		s.tellAdmins(ctx, to, key, by.Name+" withdrew a video share request",
			fmt.Sprintf("%s withdrew its video share request. There is nothing for you to answer.", by.Name))
	case StatusRevoked:
		// Both sides are told: either may have stopped it, and the other needs to know.
		s.tellAdmins(ctx, dst, key+"-target", src.Name+"'s shared video is no longer shared",
			fmt.Sprintf("The share of %s's video with your business has ended. Posts already published stay on your pages; posts that had not started were cancelled.", src.Name))
		s.tellAdmins(ctx, src, key+"-source", "A video share with "+dst.Name+" has ended",
			fmt.Sprintf("The share of your video with %s has ended. %s cannot post it any more; posts it already published stay on its pages.", dst.Name, dst.Name))
	case StatusEnded:
		why := reason
		if why == "" {
			why = "its time is up"
		}
		s.tellAdmins(ctx, dst, key+"-target", src.Name+"'s shared video is no longer shared",
			fmt.Sprintf("The share of %s's video with your business ended because %s. Posts already published stay on your pages; you can ask %s again.", src.Name, why, src.Name))
		s.tellAdmins(ctx, src, key+"-source", "A video share with "+dst.Name+" has ended",
			fmt.Sprintf("The share of your video with %s ended because %s. The video's usual removal countdown starts again if it has been posted.", dst.Name, why))
	}
}

func (s *Service) tenantOf(id uuid.UUID, a, b *ent.Tenant) *ent.Tenant {
	if a.ID == id {
		return a
	}
	return b
}

// EndForVersions ends every live, waiting or open share of the given source versions (the ad is
// being deleted for good): pending ones are cancelled, codes closed, active ones ended with a
// notice to both sides. It returns how many it ended.
func (s *Service) EndForVersions(ctx context.Context, source uuid.UUID, versionIDs []uuid.UUID, reason string) int {
	if len(versionIDs) == 0 {
		return 0
	}
	rows, err := s.DB.CreativeShare.Query().
		Where(creativeshare.SourceTenantID(source), creativeshare.VersionIDIn(versionIDs...),
			creativeshare.StatusIn(StatusPending, StatusActive, StatusOpen)).
		All(ctx)
	if err != nil {
		s.log().Warn("shares of deleted versions not read", zap.Error(err))
		return 0
	}
	done := 0
	for _, sh := range rows {
		status := map[string]string{StatusPending: StatusCancelled, StatusActive: StatusEnded, StatusOpen: StatusClosed}[sh.Status]
		if _, err := s.close(ctx, sh, status, reason); err == nil {
			done++
		}
	}
	return done
}

// sweepBatch bounds one sweep pass.
const sweepBatch = 200

// Sweep ends shares whose time is up (hourly, before the media purge): active shares end with a
// notice, waiting requests and offers expire, share codes close. It returns how many changed.
func (s *Service) Sweep(ctx context.Context) (int, error) {
	rows, err := s.DB.CreativeShare.Query().
		Where(creativeshare.StatusIn(StatusActive, StatusPending, StatusOpen), creativeshare.ExpiresAtLTE(s.now())).
		Order(ent.Asc(creativeshare.FieldExpiresAt)).
		Limit(sweepBatch).All(ctx)
	if err != nil {
		return 0, err
	}
	done := 0
	for _, sh := range rows {
		status := map[string]string{StatusPending: StatusExpired, StatusActive: StatusEnded, StatusOpen: StatusClosed}[sh.Status]
		reason := ""
		if status == StatusEnded {
			reason = "its time is up"
		}
		if _, err := s.close(ctx, sh, status, reason); err == nil {
			done++
		}
	}
	return done, nil
}

// tellAdmins emails the business's admins (its MarketFlow admins, else its notice roles).
func (s *Service) tellAdmins(ctx context.Context, t *ent.Tenant, key, subject, body string) {
	if s.Notify == nil || t == nil {
		return
	}
	emails, err := rbac.TenantAdminEmails(ctx, s.DB, t.ID, []string{rbac.RoleTenantAdmin})
	if err == nil && len(emails) == 0 {
		emails, err = rbac.TenantAdminEmails(ctx, s.DB, t.ID, rbac.NoticeRoles)
	}
	if err != nil || len(emails) == 0 {
		s.log().Info("no admin to tell about a video share", zap.String("tenant", t.ID.String()), zap.Error(err))
		return
	}
	for _, email := range emails {
		if err := s.Notify.Send(context.WithoutCancel(ctx), t.ID.String(), notifications.Message{
			Channel:        notifications.ChannelEmail,
			Recipient:      email,
			Subject:        subject,
			Body:           body,
			Metadata:       map[string]string{"source": "marketflow", "kind": "video_share"},
			IdempotencyKey: key + "-" + email,
		}); err != nil {
			s.log().Warn("video share notice not sent", zap.String("tenant", t.ID.String()), zap.Error(err))
		}
	}
}

// studioURL links to the business's Studio share panel.
func (s *Service) studioURL(t *ent.Tenant, tab string) string {
	base := strings.TrimRight(s.AppURL, "/")
	if t != nil && t.Slug != "" {
		return base + "/" + t.Slug + "/studio?shares=" + tab
	}
	return base + "/studio?shares=" + tab
}
