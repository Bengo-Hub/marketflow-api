package learning

import (
	"encoding/json"
	"sort"
	"time"
)

// betterBy is how many more sales or leads a product's ads must bring for the same money than the
// ads of the business's other products together.
const betterBy = 1.2

// bestOfferings names the products whose ads do clearly better than the rest, best first. Sales
// decide when the product and the rest both have enough of them, leads when they do not.
func bestOfferings(list []Group, enough int) []string {
	var all Group
	for _, g := range list {
		all.Spend, all.Leads, all.Sales = all.Spend+g.Spend, all.Leads+g.Leads, all.Sales+g.Sales
	}
	enough = max(enough, 1)
	share := map[string]float64{}
	var names []string
	for _, g := range list {
		rest := Group{Spend: all.Spend - g.Spend, Leads: all.Leads - g.Leads, Sales: all.Sales - g.Sales}
		if g.Spend <= 0 || rest.Spend <= 0 {
			continue
		}
		ours, theirs := float64(g.Leads), float64(rest.Leads)
		if g.Sales >= enough && rest.Sales >= enough {
			ours, theirs = float64(g.Sales), float64(rest.Sales)
		}
		if ours < float64(enough) || theirs < float64(enough) {
			continue
		}
		if s := (ours / g.Spend) / (theirs / rest.Spend); s >= betterBy {
			share[g.Name] = s
			names = append(names, g.Name)
		}
	}
	sort.Slice(names, func(i, j int) bool {
		if share[names[i]] != share[names[j]] {
			return share[names[i]] > share[names[j]]
		}
		return names[i] < names[j]
	})
	return names
}

// BestOfferings reads the names from tenant metadata, best first. Results older than their own
// window say nothing any more: a business that stopped its ads gets none.
func BestOfferings(meta map[string]any, now time.Time) []string {
	raw, err := json.Marshal(meta[ResultsKey])
	if err != nil {
		return nil
	}
	var r Results
	if json.Unmarshal(raw, &r) != nil || !now.Before(r.ComputedAt.AddDate(0, 0, r.WindowDays)) {
		return nil
	}
	return r.BestOfferings
}
