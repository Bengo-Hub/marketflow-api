package creative

import (
	"context"
	"fmt"
	"strings"

	"github.com/google/uuid"

	sharedcache "github.com/Bengo-Hub/cache"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/platform/compliance"
)

// The compliance gate of an ad (owner, 2026-12-26): approving is what lets a poster or a video be
// posted and boosted, so every way of approving passes it: the Studio, WhatsApp and the end of an
// autopilot's veto window. A file the owner made elsewhere is read first, since nobody knows what
// it says.

// WithCompliance turns the gate on; without it nothing is checked (tests).
func (s *Service) WithCompliance(g *compliance.Gate) *Service {
	s.gate = g
	return s
}

// ApproveWithReason is Approve for a person who read the gate's findings and says why the ad is
// right as it is. A finding that always stops an ad still does.
func (s *Service) ApproveWithReason(ctx context.Context, tenantID, id uuid.UUID, by *uuid.UUID, reason string) (*ent.CreativeVersion, error) {
	v, err := s.decideVia(ctx, tenantID, id, StatusApproved, by, "portal", reason)
	if err == nil {
		// Its inputs are no longer needed for review: used uploads may now be recycled.
		s.inputs.recycleLater(tenantID)
	}
	return v, err
}

// checkWords passes a version through the gate. Only one waiting for review is read: anything else
// is not about to be approved. v is loaded with its files (Service.version).
func (s *Service) checkWords(ctx context.Context, v *ent.CreativeVersion, by *uuid.UUID, channel approvalChannel, reason string) error {
	if v.Status != StatusReady || !s.gate.On(ctx) || !s.gate.Covers(ctx, v.CreatedAt) {
		return nil
	}
	ctx, cancel := compliance.Patience(ctx)
	defer cancel()
	lines, err := s.versionLines(ctx, v)
	if err != nil {
		return err
	}
	c := compliance.Check{TenantID: v.TenantID, Subject: "creative_version", SubjectID: &v.ID, Lines: lines,
		Reason: reason, By: by, Automatic: channel == ApprovalVetoWindow}
	c.Offering, c.Facts = s.offeringOf(ctx, v)
	return s.gate.Pass(ctx, c)
}

// CheckApproval asks whether ApproveFromWhatsApp would get past the gate, before anything is
// charged for the post.
func (s *Service) CheckApproval(ctx context.Context, tenantID, id, by uuid.UUID) error {
	if !s.gate.On(ctx) {
		return nil
	}
	v, err := s.version(ctx, tenantID, id)
	if err != nil {
		return err
	}
	return s.checkWords(ctx, v, &by, ApprovalWhatsApp, "")
}

// CheckCaption passes a post's caption through the gate. The ad was read when it was approved; its
// caption is written afterwards. An ad another business shares has no facts here: only the words
// themselves are read.
func (s *Service) CheckCaption(ctx context.Context, tenantID, versionID uuid.UUID, by *uuid.UUID, caption, reason string) error {
	if strings.TrimSpace(caption) == "" || !s.gate.On(ctx) {
		return nil
	}
	ctx, cancel := compliance.Patience(ctx)
	defer cancel()
	c := compliance.Check{TenantID: tenantID, Subject: "post_caption", SubjectID: &versionID, Reason: reason, By: by,
		Lines: []compliance.Line{{Key: "caption", Text: caption}}}
	c.Offering, c.Facts = s.AdFacts(ctx, tenantID, versionID)
	return s.gate.Pass(ctx, c)
}

// AdFacts is what one of the tenant's ads sells and the facts its words may rely on; empty when it
// has none.
func (s *Service) AdFacts(ctx context.Context, tenantID, versionID uuid.UUID) (offering, facts string) {
	v, err := s.version(ctx, tenantID, versionID)
	if err != nil {
		return "", ""
	}
	return s.offeringOf(ctx, v)
}

// CheckForPosting is the gate for a finished video the autopilot is about to schedule, with the
// caption it wrote. The run is automatic, so any finding hands the video to the owner.
func (s *Service) CheckForPosting(ctx context.Context, v *ent.CreativeVersion, caption string) error {
	if !s.gate.On(ctx) || !s.gate.Covers(ctx, v.CreatedAt) {
		return nil
	}
	c := compliance.Check{TenantID: v.TenantID, Subject: "creative_version", SubjectID: &v.ID, Automatic: true,
		Lines: append(copyLines(v.Copy), compliance.Line{Key: "caption", Text: caption})}
	c.Offering, c.Facts = s.offeringOf(ctx, v)
	return s.gate.Pass(ctx, c)
}

// offeringOf is what a version sells and the facts its words may rely on.
func (s *Service) offeringOf(ctx context.Context, v *ent.CreativeVersion) (name, facts string) {
	b, err := s.brief(ctx, v.TenantID, v.BriefID)
	if err != nil {
		return "", ""
	}
	return firstNonEmpty(str(b.Offering["name"]), b.Title), briefFacts(b)
}

// versionLines is everything a version says: its copy, or for an upload, and for a clip made from
// one (motion_idea.go), what the file shows.
func (s *Service) versionLines(ctx context.Context, v *ent.CreativeVersion) ([]compliance.Line, error) {
	lines := copyLines(v.Copy)
	if moved, _ := v.Metadata["finished"].(bool); !moved && !isUpload(v) {
		return lines, nil
	}
	w, err := s.uploadWords(ctx, v)
	if err != nil {
		return nil, err
	}
	for i, l := range w.Lines {
		lines = append(lines, compliance.Line{Key: fmt.Sprintf("text %d in the file", i+1), Text: l})
	}
	return lines, nil
}

// uploadWords reads what an uploaded file shows; the answer is kept, so it is read once.
func (s *Service) uploadWords(ctx context.Context, v *ent.CreativeVersion) (compliance.Words, error) {
	for _, a := range v.Edges.Assets {
		if a.Kind == AssetVideo || a.Kind == AssetImage && v.Kind == KindPoster {
			return s.gate.Words(ctx, v.TenantID, a.ID.String(), a.URL, a.Kind == AssetVideo)
		}
	}
	return compliance.Words{}, nil
}

// readUploadLater reads a new upload's words before anybody approves it, so the approval does not
// wait for it.
func (s *Service) readUploadLater(ctx context.Context, tenantID, id uuid.UUID) {
	if !s.gate.On(ctx) {
		return
	}
	ctx = context.WithoutCancel(ctx)
	go func() {
		defer sharedcache.Recover(s.logger, "upload words")
		if v, err := s.version(ctx, tenantID, id); err == nil {
			_, _ = s.uploadWords(ctx, v) // the gate logs a failure; the approval reads it again
		}
	}()
}

// copyLines names every line of an ad's copy the way its owner knows it: a poster's words, a video
// ad's script and its end card. Empty ones are dropped by the gate.
func copyLines(copyFields map[string]any) []compliance.Line {
	var out []compliance.Line
	add := func(key, text string) {
		if text = strings.TrimSpace(text); text != "" {
			out = append(out, compliance.Line{Key: key, Text: text})
		}
	}
	for _, k := range []string{"headline", "subline", "price", "cta", "caption", "primary_text", "body"} {
		add(k, str(copyFields[k]))
	}
	for i, p := range strs(copyFields["points"]) {
		add(fmt.Sprintf("point %d", i+1), p)
	}
	if script, err := scriptOf(&ent.CreativeVersion{Copy: copyFields}); err == nil {
		for i, h := range script.Hooks {
			add(fmt.Sprintf("hook %d", i+1), h)
		}
		for i, sc := range script.Scenes {
			add(fmt.Sprintf("scene %d voice", i+1), sc.Voiceover)
			add(fmt.Sprintf("scene %d caption", i+1), sc.Caption)
		}
		add("script call to action", script.CTA)
	}
	if card, ok := copyFields["end_card"].(map[string]any); ok {
		for _, k := range []string{"headline", "subline", "price", "cta"} {
			add("end card "+k, str(card[k]))
		}
	}
	return out
}
