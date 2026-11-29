package schemadiff

import "slices"

// dependentKind is the kind a dropped index or constraint has among a
// dropped column's dependents (see [Dependent]), and false for any other
// kind of drop.
func dependentKind(kind DroppedKind) (string, bool) {
	switch kind {
	case DroppedIndex:
		return "index", true
	case DroppedConstraint:
		return "constraint", true
	default:
		return "", false
	}
}

// pruneSettledDependents removes from each column drop's dependents the
// indexes and constraints that an earlier change of the plan, in before,
// already drops: a replacement swapped in, or an old object dropped after
// its replacement holds. Those are gone when the column drop runs, so the
// drop does not take them along, and listing them would tell a reviewer the
// drop removes a rule the plan keeps. A replacement that takes the old
// object's name reads only columns the desired table keeps, so it does not
// depend on the dropped column either. A dependent matches by kind and name:
// an index name is unique in its schema, a constraint dependent of this
// table carries its own name, and one of another table carries the server's
// description, which never equals a constraint name. Execution compares the
// live dependents with this list when the drop runs, so a pruned object that
// is somehow still attached is refused there, not dropped unreviewed.
func pruneSettledDependents(before, columnDrops []Change) {
	dropped := map[Dependent]bool{}
	for _, ch := range before {
		if ch.Drops == nil {
			continue
		}
		if kind, ok := dependentKind(ch.Drops.Kind); ok {
			dropped[Dependent{Kind: kind, Name: ch.Drops.Name}] = true
		}
	}
	if len(dropped) == 0 {
		return
	}
	for i := range columnDrops {
		d := columnDrops[i].Drops
		if d == nil || d.Kind != DroppedColumn {
			continue
		}
		d.DependentObjects = slices.DeleteFunc(d.DependentObjects, func(dep Dependent) bool {
			return dropped[Dependent{Kind: dep.Kind, Name: dep.Name}]
		})
		if len(d.DependentObjects) == 0 {
			d.DependentObjects = nil
		}
		d.Dependents = DependentLines(d.DependentObjects)
	}
}
