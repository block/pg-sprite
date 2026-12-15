package schemadiff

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
