package planner

import "github.com/block/pg-sprite/pkg/statement"

// RowTypeOps returns the operations of ops that change the table's row
// type, judged against the live columns in facts, in statement order: an
// ADD COLUMN of a column the table does not have, a DROP COLUMN of one it
// has, an ALTER COLUMN TYPE that changes the column's type or collation,
// and a RENAME COLUMN of a column it has to a name it lacks. A rename of a
// missing column or onto a taken name, which the server refuses, is left
// out. An operation that changes nothing is left out too: ADD COLUMN IF
// NOT EXISTS of a column the table has and DROP COLUMN IF EXISTS of one it
// lacks, which the server skips, the same operations without IF [NOT]
// EXISTS, which the server refuses, and a retype to the type and collation
// the column already has, when the planner's type model can prove the two
// the same; a retype it cannot prove the same counts. Each operation sees
// the columns the earlier ones leave, so a column dropped and added back is
// both a drop and an add.
func RowTypeOps(ops []statement.Op, facts Facts) []statement.Op {
	present := make(map[string]bool, len(facts.ColumnTypes))
	for column := range facts.ColumnTypes {
		present[column] = true
	}
	// A column this statement adds has no live type to compare a later
	// retype with, so that retype counts.
	added := map[string]bool{}
	var changed []statement.Op
	for _, op := range ops {
		switch op.Kind {
		case statement.OpAddColumn:
			if present[op.Column] {
				continue
			}
			present[op.Column] = true
			added[op.Column] = true
		case statement.OpDropColumn:
			if !present[op.Column] {
				continue
			}
			present[op.Column] = false
		case statement.OpAlterColumnType:
			if !present[op.Column] {
				continue
			}
			if !added[op.Column] && keepsLiveType(op, facts) {
				continue
			}
		case statement.OpRenameColumn:
			if !present[op.Column] || present[op.Name] {
				continue
			}
			present[op.Column], present[op.Name] = false, true
		default:
			continue
		}
		changed = append(changed, op)
	}
	return changed
}

// keepsLiveType reports whether an ALTER COLUMN TYPE names the type and
// collation the column already has. A type qualified with a schema other
// than pg_catalog, a COLLATE clause on a column with its type's default
// collation, and no COLLATE clause on a column with a collation of its own
// (which the retype resets) all count as a change.
func keepsLiveType(op statement.Op, facts Facts) bool {
	live, ok := facts.ColumnTypes[op.Column]
	if !ok {
		return false
	}
	if liveCollation, collated := facts.ColumnCollations[op.Column]; collated {
		if !keepsCollation(liveCollation, op.NewTypeCollationName) {
			return false
		}
	} else if op.NewTypeCollation != "" {
		return false
	}
	old, next := parseTypeText(live), targetTypeShape(op, true)
	if old.name == "" || next.name == "" {
		return false
	}
	return old.name == next.name && old.array == next.array && int32sEqual(old.mods, next.mods)
}
