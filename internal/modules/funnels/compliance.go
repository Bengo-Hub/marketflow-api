package funnels

import (
	"net/http"

	"github.com/google/uuid"

	"github.com/bengobox/marketflow-api/internal/platform/compliance"
)

// words are the texts a visitor reads on a page: its headline and description, version B of an A/B
// test, every block, and the text of a page built in HTML.
func words(steps []map[string]any, meta map[string]any, html string) []compliance.Line {
	out := compliance.Fields("", meta, MetaHeadline, MetaSubheadline, MetaDescription)
	if b := ReadABTest(meta).B; b.Headline != "" || b.Subheadline != "" {
		out = append(out, compliance.Line{Key: "version B headline", Text: b.Headline},
			compliance.Line{Key: "version B subheadline", Text: b.Subheadline})
	}
	out = append(out, compliance.Each("block", steps, "title", "description", "cta_text", "product_name", "product_price", "whatsapp_message")...)
	return append(out, compliance.HTML("page", html)...)
}

// newWordsPass passes a page through the compliance gate when it will be public and either its words
// change or it was not public before; false means the answer is written.
func (h *Handler) newWordsPass(w http.ResponseWriter, r *http.Request, tenantID, id uuid.UUID, req updateFunnelRequest) bool {
	if !h.Compliance.On(r.Context()) {
		return true
	}
	f, err := h.service.Get(r.Context(), tenantID, id)
	if err != nil {
		return true // the save answers it
	}
	steps, meta, html, status := f.Steps, f.Metadata, f.LandingPageHTML, f.Status
	if req.Steps != nil {
		steps = req.Steps
	}
	if req.Metadata != nil {
		meta = req.Metadata
	}
	if req.LandingPageHTML != nil {
		html = *req.LandingPageHTML
	}
	if req.Status != nil {
		status = *req.Status
	}
	after := words(steps, meta, html)
	if status != "published" || f.Status == "published" && compliance.Same(words(f.Steps, f.Metadata, f.LandingPageHTML), after) {
		return true
	}
	offering, _ := meta[MetaHeadline].(string)
	return h.Compliance.Allow(w, r, compliance.Check{TenantID: tenantID, Subject: "funnel", SubjectID: &id, Lines: after,
		Offering: offering, Reason: req.OverrideReason})
}
