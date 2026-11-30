package marketingos

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/httpapi"
	"github.com/bengobox/marketflow-api/internal/modules/tenant/metastore"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
)

// BrandSuggestionsKey is tenant metadata holding the research feed's proposed brand context
// edits (step 4): the open ones for the owner to approve or dismiss, and the closed ones, kept
// so a dismissed idea is never proposed again.
const BrandSuggestionsKey = "brand_suggestions"

// BrandSuggestion is one proposed edit. Field is positioning (replaces it), offers, objections or
// proof (adds an item).
type BrandSuggestion struct {
	ID     string `json:"id,omitempty"`
	Field  string `json:"field"`
	Text   string `json:"text"`
	Reason string `json:"reason,omitempty"`
	Source string `json:"source,omitempty"`
	At     string `json:"at,omitempty"`
	// Status is open, approved or dismissed.
	Status string `json:"status,omitempty"`
}

// BrandSuggestions is the stored list.
type BrandSuggestions struct {
	Items []BrandSuggestion `json:"items"`
	// FactsHash is the research the last request was made from; the same facts ask nothing again.
	FactsHash string `json:"facts_hash,omitempty"`
}

var suggestionFields = map[string]bool{"positioning": true, "offers": true, "objections": true, "proof": true}

func readBrandSuggestions(meta map[string]any) BrandSuggestions {
	var out BrandSuggestions
	if raw, ok := meta[BrandSuggestionsKey]; ok {
		b, _ := json.Marshal(raw)
		_ = json.Unmarshal(b, &out)
	}
	return out
}

func (s BrandSuggestions) open() []BrandSuggestion {
	out := []BrandSuggestion{}
	for _, it := range s.Items {
		if it.Status == "open" {
			out = append(out, it)
		}
	}
	return out
}

// bounded keeps every open item and the newest closed ones.
func (s *BrandSuggestions) bounded() {
	closed := 0
	out := make([]BrandSuggestion, 0, len(s.Items))
	for i := len(s.Items) - 1; i >= 0; i-- {
		it := s.Items[i]
		if it.Status != "open" {
			if closed >= maxClosedSuggestions {
				continue
			}
			closed++
		}
		out = append(out, it)
	}
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	s.Items = out
}

// brandItems are the brand context's own words a suggestion is compared with.
func brandItems(stored map[string]any) []string {
	var out []string
	if p := strings.TrimSpace(str(stored["positioning"])); p != "" {
		out = append(out, p)
	}
	for _, k := range []string{"offers", "proof", "objections"} {
		out = append(out, readList(stored[k])...)
	}
	return out
}

// suggest asks for brand context edits when this week's facts differ from the last request's,
// keeps the ones that are new against the brand context and every earlier suggestion (text, then
// meaning), and stores at most research.suggestions_max open ones.
func (f *ResearchFeed) suggest(ctx context.Context, t *ent.Tenant, facts []ResearchFact) (int, error) {
	if f.ai == nil || len(facts) == 0 {
		return 0, nil
	}
	max := intConfig(ctx, f.db, t.ID, ResearchSuggestionsMaxKey, defaultSuggestionsMax, 0, maxSuggestionsCap)
	if max == 0 {
		return 0, nil
	}
	cur := readBrandSuggestions(t.Metadata)
	hash := factsHash(facts)
	room := max - len(cur.open())
	if cur.FactsHash == hash || room <= 0 {
		return 0, nil
	}
	stored, _ := t.Metadata[MetadataKey].(map[string]any)
	brief := map[string]any{}
	for _, k := range []string{"positioning", "audience", "offers", "proof", "objections"} {
		if v, ok := stored[k]; ok {
			brief[k] = v
		}
	}
	texts := make([]string, len(facts))
	for i, fc := range facts {
		texts[i] = fc.Text
	}
	earlier := make([]string, 0, len(cur.Items))
	for _, it := range cur.Items {
		earlier = append(earlier, it.Text)
	}
	got, ok := f.ai.SuggestBrand(ctx, t.ID, brief, texts, earlier, room)
	if !ok {
		return 0, nil // no model this week; the same facts are asked again next week
	}
	var cands []BrandSuggestion
	var candTexts []string
	for _, g := range got {
		g.Field = strings.ToLower(strings.TrimSpace(g.Field))
		g.Text = strings.TrimSpace(g.Text)
		if !suggestionFields[g.Field] || g.Text == "" || len(g.Text) > maxItemLen {
			continue
		}
		cands = append(cands, g)
		candTexts = append(candTexts, g.Text)
	}
	existing := append(brandItems(stored), earlier...)
	keep := f.newCandidates(ctx, t.ID, existing, candTexts)
	stamp := f.now().UTC().Format(time.RFC3339)
	added := 0
	for _, i := range keep {
		if added >= room {
			break
		}
		c := cands[i]
		c.ID, c.Source, c.At, c.Status = uuid.NewString()[:8], ResearchSource, stamp, "open"
		c.Reason = clipRunes(strings.TrimSpace(c.Reason), 200)
		cur.Items = append(cur.Items, c)
		added++
	}
	cur.FactsHash = hash
	cur.bounded()
	return added, metastore.SetKeys(ctx, f.db, t.ID, map[string]any{BrandSuggestionsKey: cur})
}

// errSuggestion is a suggestion that cannot be applied (answered 404 or 409).
var (
	errSuggestionMissing = errors.New("suggestion not found or already handled")
	errSuggestionFull    = errors.New("that list already has 20 items; remove one first")
)

// ResolveBrandSuggestion approves or dismisses an open suggestion. Approving merges it into the
// brand context through SaveBrandContext (positioning is replaced, a list gains the item unless it
// is there already).
func (s *Service) ResolveBrandSuggestion(ctx context.Context, tenantID uuid.UUID, id string, approve bool) (BrandContext, error) {
	t, err := s.db.Tenant.Get(ctx, tenantID)
	if err != nil {
		return BrandContext{}, err
	}
	cur := readBrandSuggestions(t.Metadata)
	idx := -1
	for i, it := range cur.Items {
		if it.ID == id && it.Status == "open" {
			idx = i
		}
	}
	if idx < 0 {
		return BrandContext{}, errSuggestionMissing
	}
	it := cur.Items[idx]
	var bc BrandContext
	if approve {
		if bc, err = s.GetBrandContext(ctx, tenantID); err != nil {
			return bc, err
		}
		if bc.Objections == nil {
			bc.Objections = []string{}
		}
		switch it.Field {
		case "positioning":
			bc.Positioning = it.Text
		default:
			list := map[string]*[]string{"offers": &bc.Offers, "proof": &bc.Proof, "objections": &bc.Objections}[it.Field]
			if list == nil {
				return bc, errSuggestionMissing
			}
			dup := false
			for _, v := range *list {
				if NormFact(v) == NormFact(it.Text) {
					dup = true
				}
			}
			if !dup {
				if len(*list) >= maxListLen {
					return bc, errSuggestionFull
				}
				*list = append(*list, it.Text)
			}
		}
		if bc, err = s.SaveBrandContext(ctx, tenantID, bc); err != nil {
			return bc, err
		}
		cur.Items[idx].Status = "approved"
	} else {
		cur.Items[idx].Status = "dismissed"
	}
	cur.bounded()
	return bc, s.setKeys(ctx, tenantID, map[string]any{BrandSuggestionsKey: cur})
}

// ListBrandSuggestions handles GET /api/v1/tenant/marketing-context/suggestions: the open ones.
// @Summary Brand context suggestions from the weekly market research
// @Tags MarketingOS
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Success 200 {object} map[string]interface{}
// @Security bearerAuth
// @Router /tenant/marketing-context/suggestions [get]
func (h *Handler) ListBrandSuggestions(w http.ResponseWriter, r *http.Request) {
	tid, ok := tenantOf(w, r)
	if !ok {
		return
	}
	t, err := h.svc.db.Tenant.Get(r.Context(), tid)
	if err != nil {
		h.fail(w, err)
		return
	}
	httpapi.JSON(w, http.StatusOK, map[string]any{"suggestions": readBrandSuggestions(t.Metadata).open()})
}

// ApproveBrandSuggestion handles POST /api/v1/tenant/marketing-context/suggestions/{id}/approve.
// @Summary Approve a brand context suggestion (merges it into the brand context)
// @Tags MarketingOS
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param id path string true "Suggestion id"
// @Success 200 {object} BrandContext
// @Failure 404 {object} httpapi.ErrorResponse
// @Failure 409 {object} httpapi.ErrorResponse
// @Security bearerAuth
// @Router /tenant/marketing-context/suggestions/{id}/approve [post]
func (h *Handler) ApproveBrandSuggestion(w http.ResponseWriter, r *http.Request) {
	h.resolveSuggestion(w, r, true)
}

// DismissBrandSuggestion handles POST /api/v1/tenant/marketing-context/suggestions/{id}/dismiss.
// @Summary Dismiss a brand context suggestion
// @Tags MarketingOS
// @Produce json
// @Param X-Tenant-ID header string true "Tenant UUID"
// @Param id path string true "Suggestion id"
// @Success 204
// @Failure 404 {object} httpapi.ErrorResponse
// @Security bearerAuth
// @Router /tenant/marketing-context/suggestions/{id}/dismiss [post]
func (h *Handler) DismissBrandSuggestion(w http.ResponseWriter, r *http.Request) {
	h.resolveSuggestion(w, r, false)
}

func (h *Handler) resolveSuggestion(w http.ResponseWriter, r *http.Request, approve bool) {
	tid, ok := tenantOf(w, r)
	if !ok {
		return
	}
	bc, err := h.svc.ResolveBrandSuggestion(r.Context(), tid, chi.URLParam(r, "id"), approve)
	switch {
	case errors.Is(err, errSuggestionMissing):
		httpapi.Error(w, http.StatusNotFound, "not_found", err.Error(), nil)
	case errors.Is(err, errSuggestionFull):
		httpapi.Error(w, http.StatusConflict, "list_full", err.Error(), nil)
	case err != nil && !ent.IsNotFound(err) && approve:
		httpapi.Error(w, http.StatusBadRequest, "invalid_context", err.Error(), nil)
	case err != nil:
		h.fail(w, err)
	case approve:
		httpapi.JSON(w, http.StatusOK, bc)
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}
