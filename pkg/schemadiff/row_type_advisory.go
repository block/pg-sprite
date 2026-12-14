package schemadiff

import (
	"slices"

	"github.com/block/pg-sprite/pkg/statement"
)

// RowTypeAdvisories reports, as an [AdvisoryRowTypeChange], every column
// whose change Diff plans for the same models and which changes the table's
// row type: each live column desired drops or retypes, in live order, then
// each column desired adds, in desired order. A copy-and-swap retype counts
// too: its swap gives the name a new table, and PostgreSQL re-analyzes a
// prepared statement against the table the name then points at. A change
// that keeps every column and its type, such as an index, a constraint, a
// default, or NOT NULL, reports none.
func RowTypeAdvisories(live, desired Model) []Advisory {
	return rowTypeAdvisories(append(droppedOrRetypedColumns(live, desired), addedColumns(live, desired)...))
}

// AlterRowTypeAdvisories reports, as an [AdvisoryRowTypeChange], every
// column one submitted statement adds, drops, or retypes, given its parsed
// operations: the same three column changes RowTypeAdvisories reports for
// a desired-state plan, in statement order, once per column however many
// of its operations name it. A copy-and-swap retype and a statement the
// planner runs as a safer sequence count the same, since the advisory is
// about the change the statement makes, not how it runs. Every other
// operation reports none.
func AlterRowTypeAdvisories(ops []statement.Op) []Advisory {
	var names []string
	for _, op := range ops {
		if changesRowType(op.Kind) {
			names = append(names, op.Column)
		}
	}
	return rowTypeAdvisories(names)
}

// changesRowType reports whether an operation of kind adds, drops, or
// retypes a column, the operations Diff plans as add-column, drop-column,
// and alter-type.
func changesRowType(kind statement.OpKind) bool {
	switch kind {
	case statement.OpAddColumn, statement.OpDropColumn, statement.OpAlterColumnType:
		return true
	}
	return false
}

// rowTypeAdvisories is one row-type-change advisory for each distinct
// column in columns, in the order each first appears.
func rowTypeAdvisories(columns []string) []Advisory {
	var advisories []Advisory
	var seen []string
	for _, name := range columns {
		if slices.Contains(seen, name) {
			continue
		}
		seen = append(seen, name)
		advisories = append(advisories, Advisory{Kind: AdvisoryRowTypeChange, Column: name})
	}
	return advisories
}

// droppedOrRetypedColumns names, in live order, each live column desired
// does not hold or holds with another type.
func droppedOrRetypedColumns(live, desired Model) []string {
	desiredCols := columnsByName(desired.Columns)
	var names []string
	for _, col := range live.Columns {
		if want, kept := desiredCols[col.Name]; !kept || want.Type != col.Type {
			names = append(names, col.Name)
		}
	}
	return names
}

// addedColumns names, in desired order, each desired column the live table
// does not hold.
func addedColumns(live, desired Model) []string {
	liveCols := columnsByName(live.Columns)
	var names []string
	for _, col := range desired.Columns {
		if _, ok := liveCols[col.Name]; !ok {
			names = append(names, col.Name)
		}
	}
	return names
}
