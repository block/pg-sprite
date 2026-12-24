package schemadiff

import "github.com/block/pg-sprite/pkg/statement"

// RowTypeAdvisories reports, as an [AdvisoryRowTypeChange], each change
// that adds, drops, or retypes a column, in the order of changes, with how
// the column changes. Each changes the table's row type. A copy-and-swap
// retype counts too: its swap gives the name a new table, and PostgreSQL
// re-analyzes a prepared statement against the table the name then points
// at. A change that keeps every column and its type, such as an index, a
// constraint, a default, or NOT NULL, reports none. A caller passes only the
// changes its plan will run, so a refused change reports nothing.
func RowTypeAdvisories(changes []Change) []Advisory {
	var advisories []Advisory
	for _, ch := range changes {
		if change := columnChangeOf(ch.Kind); change != "" {
			advisories = append(advisories, Advisory{Kind: AdvisoryRowTypeChange, Column: ch.Column, Change: change})
		}
	}
	return advisories
}

// AlterRowTypeAdvisories reports, as an [AdvisoryRowTypeChange], each
// operation of one submitted statement that adds, drops, retypes, or
// renames a column, given its parsed operations, in statement order, with
// how the column changes: the three changes RowTypeAdvisories reports for a
// desired-state plan, and a rename, which a desired file cannot express and
// which names the column by its new name and carries its old one. A
// copy-and-swap retype and a statement the planner runs as a safer sequence
// count the same, since the advisory is about the change the statement
// makes, not how it runs. Every other operation reports none. It judges
// each operation by its kind alone; the dry run passes only the operations
// planner.RowTypeOps finds change the live table.
func AlterRowTypeAdvisories(ops []statement.Op) []Advisory {
	var advisories []Advisory
	for _, op := range ops {
		column, change := opColumnChangeOf(op)
		if change == "" {
			continue
		}
		advisory := Advisory{Kind: AdvisoryRowTypeChange, Column: column, Change: change}
		if change == ColumnRenamed {
			advisory.PreviousColumn = op.Column
		}
		advisories = append(advisories, advisory)
	}
	return advisories
}

// opColumnChangeOf says which column op changes in the row type and how:
// the column an add, drop, or retype names, or the new name of a renamed
// column. The change is "" for an operation that keeps the row type.
func opColumnChangeOf(op statement.Op) (string, ColumnChange) {
	switch op.Kind {
	case statement.OpAddColumn:
		return op.Column, ColumnAdded
	case statement.OpDropColumn:
		return op.Column, ColumnDropped
	case statement.OpAlterColumnType:
		return op.Column, ColumnRetyped
	case statement.OpRenameColumn:
		return op.Name, ColumnRenamed
	}
	return "", ""
}

// columnChangeOf says how a change of kind changes its column, or "" for a
// kind that keeps the table's row type.
func columnChangeOf(kind ChangeKind) ColumnChange {
	switch kind {
	case ChangeAddColumn:
		return ColumnAdded
	case ChangeDropColumn:
		return ColumnDropped
	case ChangeAlterType:
		return ColumnRetyped
	}
	return ""
}
