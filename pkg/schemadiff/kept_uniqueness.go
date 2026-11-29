package schemadiff

import (
	"slices"
	"strings"

	"github.com/block/pg-sprite/pkg/statement"
)

// uniquenessKeeper returns the name of the desired unique index or key that
// rejects every duplicate the unique index or unique constraint ch drops
// rejects, and is in place when ch runs, or "" when there is none or ch
// drops something else. An object is in place when the live table already
// has it as the desired table declares it, or when ch waits for the plan's
// adds, which build every desired object the live table lacks. An object
// under the dropped name is never one: the drop clears that name first.
//
// The answer only names a keeper, so whatever it cannot prove gives no
// keeper rather than an error: a key on a column the plan retypes, whose
// equality the new type decides, and a key it cannot read, such as a
// temporal key the parser's grammar does not know.
func (h heldDrops) uniquenessKeeper(ch Change, waits, partitioned bool, desired Model) string {
	dropped, ok := h.droppedUniqueKey(ch)
	if !ok {
		return ""
	}
	type candidate struct {
		name string
		key  func() (statement.UniqueKey, error)
		kept bool
	}
	var candidates []candidate
	for _, con := range desired.Constraints {
		if con.Name == ch.Drops.Name || (!con.Primary && !isUniqueConstraint(con)) {
			continue
		}
		live, ok := h.liveCons[con.Name]
		candidates = append(candidates, candidate{
			name: con.Name,
			key:  func() (statement.UniqueKey, error) { return statement.ParseUniqueConstraint(con.Def) },
			kept: ok && !constraintNeedsDrop(live, h.desiredCons),
		})
	}
	for _, ix := range desired.Indexes {
		if ix.Name == ch.Drops.Name || !isUniqueIndex(ix) {
			continue
		}
		live, ok := h.liveIdx[ix.Name]
		candidates = append(candidates, candidate{
			name: ix.Name,
			key:  func() (statement.UniqueKey, error) { return statement.ParseUniqueIndex(ix.Def) },
			kept: ok && !live.Invalid && !indexNeedsDrop(partitioned, live, h.desiredIdx),
		})
	}
	slices.SortFunc(candidates, func(a, b candidate) int { return strings.Compare(a.name, b.name) })
	for _, c := range candidates {
		if !waits && !c.kept {
			continue
		}
		key, err := c.key()
		if err != nil || h.retypesAny(key) {
			continue
		}
		if key.Enforces(dropped) {
			return c.name
		}
	}
	return ""
}

// retypesAny reports whether the plan changes the type of a column key
// compares. The key's collation and operator class print empty when they
// are the type's default, so the same printed key compares values
// differently under the new type.
func (h heldDrops) retypesAny(key statement.UniqueKey) bool {
	for _, col := range key.Columns {
		if h.retyped[col.Column] {
			return true
		}
	}
	return false
}

// droppedUniqueKey returns the unique key ch drops when ch drops a live
// unique index or unique constraint whose key it can read.
func (h heldDrops) droppedUniqueKey(ch Change) (statement.UniqueKey, bool) {
	if ch.Drops == nil {
		return statement.UniqueKey{}, false
	}
	var key statement.UniqueKey
	var err error
	switch ch.Drops.Kind {
	case DroppedIndex:
		ix, ok := h.liveIdx[ch.Drops.Name]
		if !ok || !isUniqueIndex(ix) {
			return statement.UniqueKey{}, false
		}
		key, err = statement.ParseUniqueIndex(ix.Def)
	case DroppedConstraint:
		con, ok := h.liveCons[ch.Drops.Name]
		if !ok || !isUniqueConstraint(con) {
			return statement.UniqueKey{}, false
		}
		key, err = statement.ParseUniqueConstraint(con.Def)
	default:
		return statement.UniqueKey{}, false
	}
	if err != nil {
		return statement.UniqueKey{}, false
	}
	return key, true
}

// lookupKeeper returns the name of the desired index or key that answers
// every lookup the index ch drops answers, and is in place when ch runs, or
// "" when there is none or ch drops something else. The dropped index may
// be a plain index, a unique index, or the index of a unique constraint: a
// replacement that serves its lookups need not keep its rule, which
// uniquenessKeeper answers apart. The second result reports that the plan
// builds the keeper rather than keeping it from the live table. The rules
// for being in place are uniquenessKeeper's: kept from the live table as
// the desired table declares it, or built by the plan's adds when ch waits
// for them, and never an object under the dropped name.
//
// Whatever it cannot prove gives no keeper: an index or key on a column the
// plan retypes, whose ordering the new type decides, and one it cannot
// read. The answer is worked out once for each drop and kept, since the
// plan asks it again for every place the drop could go.
func (h heldDrops) lookupKeeper(ch Change, waits bool) (string, bool) {
	if ch.Drops == nil {
		return "", false
	}
	query := lookupQuery{kind: ch.Drops.Kind, name: ch.Drops.Name, waits: waits}
	if answer, ok := h.lookups[query]; ok {
		return answer.keeper, answer.built
	}
	var answer lookupAnswer
	if dropped, ok := h.droppedLookup(ch); ok {
		answer.keeper, answer.built = h.findLookupKeeper(ch.Drops.Name, dropped, waits)
	}
	if h.lookups != nil {
		h.lookups[query] = answer
	}
	return answer.keeper, answer.built
}

// lookupQuery is one question put to lookupKeeper: a drop, and whether it
// waits for the plan's adds.
type lookupQuery struct {
	kind  DroppedKind
	name  string
	waits bool
}

// lookupAnswer is lookupKeeper's answer to a lookupQuery.
type lookupAnswer struct {
	keeper string
	built  bool
}

// droppedLookup returns what the index ch drops offers a query, when ch
// drops a live index or the index of a live unique constraint and its
// definition can be read. A primary key is not one: a table that keeps a
// key keeps it as a primary key, which is swapped in, never held.
func (h heldDrops) droppedLookup(ch Change) (statement.IndexLookup, bool) {
	var lookup statement.IndexLookup
	var err error
	switch ch.Drops.Kind {
	case DroppedIndex:
		ix, ok := h.liveIdx[ch.Drops.Name]
		if !ok {
			return statement.IndexLookup{}, false
		}
		lookup, err = statement.ParseIndexLookup(ix.Def)
	case DroppedConstraint:
		con, ok := h.liveCons[ch.Drops.Name]
		if !ok || !isUniqueConstraint(con) {
			return statement.IndexLookup{}, false
		}
		lookup, err = statement.ParseConstraintLookup(con.Def)
	default:
		return statement.IndexLookup{}, false
	}
	if err != nil {
		return statement.IndexLookup{}, false
	}
	return lookup, true
}

// findLookupKeeper returns the desired index or key, other than the one
// named dropping, that serves dropped and is in place when the drop runs,
// and whether the plan builds it.
func (h heldDrops) findLookupKeeper(dropping string, dropped statement.IndexLookup, waits bool) (string, bool) {
	type candidate struct {
		name   string
		lookup func() (statement.IndexLookup, error)
		kept   bool
	}
	var candidates []candidate
	for _, con := range h.desired.Constraints {
		if con.Name == dropping || (!con.Primary && !isUniqueConstraint(con)) {
			continue
		}
		live, ok := h.liveCons[con.Name]
		candidates = append(candidates, candidate{
			name:   con.Name,
			lookup: func() (statement.IndexLookup, error) { return statement.ParseConstraintLookup(con.Def) },
			kept:   ok && !constraintNeedsDrop(live, h.desiredCons),
		})
	}
	for _, want := range h.desired.Indexes {
		if want.Name == dropping {
			continue
		}
		live, ok := h.liveIdx[want.Name]
		candidates = append(candidates, candidate{
			name:   want.Name,
			lookup: func() (statement.IndexLookup, error) { return statement.ParseIndexLookup(want.Def) },
			kept:   ok && !live.Invalid && !indexNeedsDrop(h.partitioned, live, h.desiredIdx),
		})
	}
	// A keeper the live table already has comes first: the drop need not
	// wait for it.
	slices.SortFunc(candidates, func(a, b candidate) int {
		if a.kept != b.kept {
			if a.kept {
				return -1
			}
			return 1
		}
		return strings.Compare(a.name, b.name)
	})
	for _, c := range candidates {
		if !waits && !c.kept {
			continue
		}
		lookup, err := c.lookup()
		if err != nil || h.retypesAnyLookup(lookup) || !lookup.Serves(dropped) {
			continue
		}
		return c.name, !c.kept
	}
	return "", false
}

// retypesAnyLookup reports whether the plan changes the type of a column an
// index's key orders by.
func (h heldDrops) retypesAnyLookup(lookup statement.IndexLookup) bool {
	for _, col := range lookup.Columns {
		if h.retyped[col.Column] {
			return true
		}
	}
	return false
}
