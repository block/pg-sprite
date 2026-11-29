package statement

import (
	"fmt"

	pganalyze "github.com/pganalyze/pg_query_go/v6"
)

// IndexLookup is what an index offers a query: its access method, its key
// elements in order, the extra columns it carries for index-only scans, and
// the rows it covers.
type IndexLookup struct {
	// Method is the index access method.
	Method string
	// Columns are the key elements in key order.
	Columns []IndexLookupColumn
	// Includes reports INCLUDE columns, which let an index-only scan read
	// columns outside the key.
	Includes bool
	// Predicate is the deparsed WHERE clause of a partial index, empty for
	// every other index.
	Predicate string
}

// IndexLookupColumn is one key element of an IndexLookup.
type IndexLookupColumn struct {
	// Column is the column a plain element names, empty for an expression.
	Column string
	// Collation is the element's explicit collation, empty when it has none.
	Collation string
	// OpClass is the element's explicit operator class, empty when it has
	// none.
	OpClass string
	// Ordering is the element's sort direction and NULLS placement as
	// written, empty for the defaults.
	Ordering string
}

// ParseIndexLookup reads what a CREATE INDEX statement, unique or not,
// offers a query.
func ParseIndexLookup(def string) (IndexLookup, error) {
	idx, _, err := parseCreateIndex(def)
	if err != nil {
		return IndexLookup{}, fmt.Errorf("parse index %q: %w", def, err)
	}
	lookup := IndexLookup{Method: idx.GetAccessMethod(), Includes: len(idx.GetIndexIncludingParams()) > 0}
	if lookup.Method == "" {
		lookup.Method = "btree"
	}
	for _, p := range idx.GetIndexParams() {
		elem := p.GetIndexElem()
		lookup.Columns = append(lookup.Columns, IndexLookupColumn{
			Column:    elem.GetName(),
			Collation: joinNames(elem.GetCollation()),
			OpClass:   joinNames(elem.GetOpclass()),
			Ordering:  elementOrdering(elem),
		})
	}
	if where := idx.GetWhereClause(); where != nil {
		predicate, err := deparseOne(&pganalyze.Node{Node: &pganalyze.Node_SelectStmt{
			SelectStmt: &pganalyze.SelectStmt{WhereClause: where},
		}})
		if err != nil {
			return IndexLookup{}, fmt.Errorf("render predicate of index %q: %w", def, err)
		}
		lookup.Predicate = predicate
	}
	return lookup, nil
}

// ParseConstraintLookup reads what the index of a unique constraint or
// primary key offers a query, from its definition as pg_get_constraintdef
// prints it: a btree over its plain columns, in key order, with the INCLUDE
// columns it carries.
func ParseConstraintLookup(def string) (IndexLookup, error) {
	con, err := parseKeyConstraint(def)
	if err != nil {
		return IndexLookup{}, err
	}
	lookup := IndexLookup{Method: "btree", Includes: len(con.GetIncluding()) > 0}
	for _, k := range con.GetKeys() {
		lookup.Columns = append(lookup.Columns, IndexLookupColumn{Column: k.GetString_().GetSval()})
	}
	return lookup, nil
}

// Serves reports whether k answers every lookup dropped answers, so a
// query planned on dropped can use k instead. That holds when both are
// btree indexes, dropped's key is plain columns that lead k's key in the
// same order, each with the same collation, operator class, and ordering,
// k covers at least the rows dropped covers, and dropped carries no
// INCLUDE columns, whose index-only scans k might not offer. A btree is the
// one method whose leading columns serve a lookup on their own.
func (k IndexLookup) Serves(dropped IndexLookup) bool {
	if k.Method != "btree" || dropped.Method != "btree" || dropped.Includes {
		return false
	}
	if len(dropped.Columns) == 0 || len(dropped.Columns) > len(k.Columns) {
		return false
	}
	for i, col := range dropped.Columns {
		if col.Column == "" || k.Columns[i] != col {
			return false
		}
	}
	return k.Predicate == "" || k.Predicate == dropped.Predicate
}

// elementOrdering renders an index element's sort direction and NULLS
// placement as written, empty for the defaults. An explicit ASC is the
// default direction, so it renders empty too.
func elementOrdering(elem *pganalyze.IndexElem) string {
	ordering := ""
	if elem.GetOrdering() == pganalyze.SortByDir_SORTBY_DESC {
		ordering = "DESC"
	}
	switch elem.GetNullsOrdering() {
	case pganalyze.SortByNulls_SORTBY_NULLS_FIRST:
		ordering += " NULLS FIRST"
	case pganalyze.SortByNulls_SORTBY_NULLS_LAST:
		ordering += " NULLS LAST"
	}
	return ordering
}
