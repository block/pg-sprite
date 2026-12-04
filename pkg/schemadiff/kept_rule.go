package schemadiff

import (
	"slices"
	"strings"
)

// ruleKeeper returns the name of the desired constraint that checks every
// row against the rule the CHECK or foreign key ch drops, and is in place
// when ch runs, or "" when there is none or ch drops something else. It is a
// constraint the desired table declares under another name with the dropped
// one's definition: kept from the live table as the desired table declares
// it, or added and validated by the plan before ch, when ch waits for the
// plan's adds.
func (h heldDrops) ruleKeeper(ch Change, waits bool) string {
	if ch.Drops == nil || ch.Drops.Kind != DroppedConstraint {
		return ""
	}
	dropped, ok := h.liveCons[ch.Drops.Name]
	if !ok || (!dropped.ForeignKey && !isCheckConstraint(dropped)) {
		return ""
	}
	var keepers []string
	for _, con := range h.desired.Constraints {
		if con.Name == dropped.Name || con.Def != dropped.Def {
			continue
		}
		live, isLive := h.liveCons[con.Name]
		inPlace := waits
		if isLive {
			inPlace = !constraintNeedsDrop(live, h.desiredCons)
		}
		if !inPlace {
			continue
		}
		keepers = append(keepers, con.Name)
	}
	if len(keepers) == 0 {
		return ""
	}
	slices.SortFunc(keepers, strings.Compare)
	return keepers[0]
}
