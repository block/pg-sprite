package schemadiff

// RowTypeAdvisories reports, as an [AdvisoryRowTypeChange], every column
// whose change Diff plans for the same models and which changes the table's
// row type: each live column desired drops or retypes, in live order, then
// each column desired adds, in desired order. A copy-and-swap retype counts
// too: its swap gives the name a new table, and PostgreSQL re-analyzes a
// prepared statement against the table the name then points at. A change
// that keeps every column and its type, such as an index, a constraint, a
// default, or NOT NULL, reports none.
func RowTypeAdvisories(live, desired Model) []Advisory {
	var advisories []Advisory
	for _, name := range append(droppedOrRetypedColumns(live, desired), addedColumns(live, desired)...) {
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
