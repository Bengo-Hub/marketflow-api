package leads

import (
	"context"
	"fmt"
	"strings"

	"github.com/bengobox/marketflow-api/internal/ent"
	"github.com/bengobox/marketflow-api/internal/ent/lead"
	"github.com/bengobox/marketflow-api/internal/ent/leadscoringrule"
	"github.com/bengobox/marketflow-api/internal/platform/leadscoring"
	"github.com/bengobox/marketflow-api/internal/platform/svcconfig"
	"github.com/google/uuid"
)

// ScoringCondition is a single condition within a lead scoring rule.
// JSON: {"field": "source", "op": "eq", "value": "meta_ad"}
type ScoringCondition struct {
	Field string `json:"field"`
	Op    string `json:"op"` // eq | neq | in | contains | gte | lte | exists | missing
	Value any    `json:"value"`
}

// EffectiveRules are the rules that score the tenant's leads and whether they are inherited: the
// tenant's own active rule rows when it has any rows at all (made before rules were shared
// config), else leadscoring.Key (the tenant's row, else the platform's).
func (s *Service) EffectiveRules(ctx context.Context, tenantID uuid.UUID) ([]leadscoring.Rule, bool, error) {
	own, err := s.client.LeadScoringRule.Query().
		Where(leadscoringrule.TenantID(tenantID)).
		Order(ent.Asc(leadscoringrule.FieldSortOrder)).
		All(ctx)
	if err != nil {
		return nil, false, fmt.Errorf("load scoring rules: %w", err)
	}
	if len(own) > 0 {
		var out []leadscoring.Rule
		for _, r := range own {
			if r.IsActive {
				out = append(out, leadscoring.Rule{ID: r.ID.String(), Name: r.Name, Conditions: r.Conditions, Delta: r.ScoreDelta, SortOrder: r.SortOrder})
			}
		}
		return out, false, nil
	}
	tenantRow := svcconfig.TenantValue(ctx, s.client, tenantID, leadscoring.Key) != ""
	return leadscoring.Parse(svcconfig.Object(ctx, s.client, tenantID, leadscoring.Key)), !tenantRow, nil
}

// RecalculateScore recomputes the lead score with the tenant's effective rules (EffectiveRules).
// The final score is clamped to 0 to 100.
func (s *Service) RecalculateScore(ctx context.Context, tenantID, leadID uuid.UUID) (*ent.Lead, error) {
	target, err := s.client.Lead.Query().
		Where(lead.ID(leadID), lead.TenantID(tenantID)).
		Only(ctx)
	if err != nil {
		return nil, fmt.Errorf("get lead for scoring: %w", err)
	}
	rules, inherited, err := s.EffectiveRules(ctx, tenantID)
	if err != nil {
		return nil, err
	}

	score := 0
	breakdown := make([]map[string]any, 0, len(rules))
	for _, rule := range rules {
		matched := evalConditions(rule.Conditions, target)
		delta := 0
		if matched {
			delta = rule.Delta
			score += delta
		}
		breakdown = append(breakdown, map[string]any{
			"rule_id":   rule.ID,
			"rule_name": rule.Name,
			"delta":     delta,
			"matched":   matched,
		})
	}
	score = max(0, min(100, score))

	updated, err := target.Update().
		SetScore(score).
		SetAiScoreBreakdown(map[string]any{"rules": breakdown, "inherited": inherited}).
		Save(ctx)
	if err != nil {
		return nil, fmt.Errorf("save lead score: %w", err)
	}
	if s.logger != nil {
		s.logger.Sugar().Infow("lead score recalculated", "lead_id", leadID, "score", score, "rules_evaluated", len(rules))
	}
	return updated, nil
}

// evalConditions checks whether all conditions in a rule's JSON map match the given lead.
// Conditions are either one {"field","op","value"} or {"conditions": [...]} (all must match).
func evalConditions(conditionsMap map[string]any, l *ent.Lead) bool {
	if rawList, ok := conditionsMap["conditions"]; ok {
		list, ok := rawList.([]any)
		if !ok {
			return false
		}
		for _, item := range list {
			m, ok := item.(map[string]any)
			if !ok || !evalSingleCondition(m, l) {
				return false
			}
		}
		return true
	}
	return evalSingleCondition(conditionsMap, l)
}

// leadField is a lead's value for a scoring field, "" when it has none.
func leadField(l *ent.Lead, field string) (any, bool) {
	str := func(p *string) any {
		if p == nil {
			return ""
		}
		return *p
	}
	switch field {
	case "source":
		return l.Source, true
	case "lead_type":
		return l.LeadType, true
	case "status":
		return l.Status, true
	case "interest":
		return str(l.Interest), true
	case "email":
		return str(l.Email), true
	case "phone":
		return str(l.Phone), true
	case "utm_source":
		return str(l.UtmSource), true
	case "utm_medium":
		return str(l.UtmMedium), true
	case "utm_campaign":
		return str(l.UtmCampaign), true
	case "campaign":
		if l.CampaignID != nil {
			return l.CampaignID.String(), true
		}
		return "", true
	case "funnel":
		if l.FunnelID != nil {
			return l.FunnelID.String(), true
		}
		return "", true
	case "gclid":
		v, _ := l.Metadata["gclid"].(string)
		return v, true
	case "score":
		return float64(l.Score), true
	case "replies":
		// The lead's own WhatsApp messages to the business (worker countLeadReply).
		n, _ := l.Metadata["wa_reply_count"].(float64)
		return n, true
	case "handoff_reason":
		// Why the assistant passed the lead to the team: "asked for a person" or a budget at or
		// above the hand-off value are buying signals.
		v, _ := l.Metadata["sales_handoff_reason"].(string)
		return v, true
	}
	return nil, false
}

func evalSingleCondition(cond map[string]any, l *ent.Lead) bool {
	field, _ := cond["field"].(string)
	op, _ := cond["op"].(string)
	expected := cond["value"]
	actual, known := leadField(l, field)
	if !known {
		return false // unknown field: the condition does not match
	}
	text := strings.TrimSpace(fmt.Sprintf("%v", actual))
	switch op {
	case "exists":
		return text != ""
	case "missing":
		return text == ""
	case "eq":
		return strings.EqualFold(text, fmt.Sprintf("%v", expected))
	case "neq":
		return !strings.EqualFold(text, fmt.Sprintf("%v", expected))
	case "in":
		list, _ := expected.([]any)
		for _, v := range list {
			if strings.EqualFold(text, fmt.Sprintf("%v", v)) {
				return true
			}
		}
		return false
	case "contains":
		return text != "" && containsStr(strings.ToLower(text), strings.ToLower(fmt.Sprintf("%v", expected)))
	case "gte":
		return toFloat(actual) >= toFloat(expected)
	case "lte":
		return toFloat(actual) <= toFloat(expected)
	}
	return false
}

func containsStr(s, sub string) bool {
	return len(s) >= len(sub) && (s == sub ||
		(len(sub) > 0 && searchStr(s, sub)))
}

func searchStr(s, sub string) bool {
	for i := 0; i <= len(s)-len(sub); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

func toFloat(v any) float64 {
	switch x := v.(type) {
	case float64:
		return x
	case float32:
		return float64(x)
	case int:
		return float64(x)
	case int64:
		return float64(x)
	}
	return 0
}
