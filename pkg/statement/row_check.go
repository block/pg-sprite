package statement

import (
	"errors"
	"fmt"
	"strings"

	pganalyze "github.com/pganalyze/pg_query_go/v6"
)

// RowRule is the kind of rule a step checks a table's existing rows against.
// Each one is broken differently and fixed differently, so a failure names
// it rather than leaving the reader to work out which rule the rows break.
type RowRule int

// The rules a step can check existing rows against.
const (
	// RowRuleUnique is a unique index, unique constraint, or primary key:
	// no two covered rows hold equal values in its key.
	RowRuleUnique RowRule = iota + 1
	// RowRuleForeignKey is a foreign key: every row's key matches a row of
	// the parent table.
	RowRuleForeignKey
	// RowRuleCheck is a CHECK constraint: no row makes its expression false.
	RowRuleCheck
	// RowRuleNotNull is a column becoming NOT NULL, directly or through the
	// CHECK (col IS NOT NULL) a plan validates ahead of SET NOT NULL.
	RowRuleNotNull
)

// RowCheck is the rule a step checks a table's existing rows against, read
// from the step's own SQL, and a query that lists the rows that break it.
type RowCheck struct {
	// Rule is the kind of rule the step checks.
	Rule RowRule
	// Constraint names the constraint or index the step adds or validates,
	// empty for a SET NOT NULL or a definition that names none.
	Constraint string
	// Column is the column a NOT NULL rule covers.
	Column string
	// Parent is the table a foreign key references, quoted, and qualified
	// whenever its schema is known.
	Parent string
	// MatchFull reports a foreign key of more than one column under MATCH
	// FULL, which refuses a row whose key is partly NULL as well as a row
	// whose parent is missing.
	MatchFull bool
	// Finder is a query that lists at most the requested number of rows
	// that break the rule, rendered by the PostgreSQL deparser. It selects
	// exactly the rows the server refuses, so it is left empty whenever the
	// definition cannot be turned into such a query: a key element with an
	// operator class, whose equality the query cannot reproduce; a foreign
	// key that leaves its referenced columns implicit; or a parent whose
	// schema depends on the search path.
	Finder string
}

// StepRowCheck reads the rule a plan step checks the existing rows of
// schema.table against. A VALIDATE CONSTRAINT names only the constraint, so
// validatedDef supplies the definition it validates, as pg_get_constraintdef
// prints it; every other step carries its own. Names the step leaves
// unqualified resolve the way the plan's introspection resolves them: on the
// table's schema, then public.
//
// It reports false for a step that checks no rule it adds or validates: a
// constraint added NOT VALID, an ADD CONSTRAINT ... USING INDEX, a
// non-unique index, or any other statement, such as an ALTER COLUMN TYPE
// that re-checks a CHECK the table already has. It returns an error only for
// SQL that is not one statement.
func StepRowCheck(schema, table, sql, validatedDef string, limit int) (RowCheck, bool, error) {
	if limit <= 0 {
		return RowCheck{}, false, fmt.Errorf("row check limit %d is not positive", limit)
	}
	node, err := parseSingle(sql)
	if err != nil {
		return RowCheck{}, false, fmt.Errorf("read rows step %q checks: %w", sql, err)
	}
	f := finder{schema: schema, table: qualifiedTable(schema, table), limit: limit}
	if idx := node.GetIndexStmt(); idx != nil {
		if !idx.GetUnique() {
			return RowCheck{}, false, nil
		}
		return f.uniqueIndex(idx), true, nil
	}
	alter := node.GetAlterTableStmt()
	if alter == nil || len(alter.GetCmds()) != 1 {
		return RowCheck{}, false, nil
	}
	cmd := alter.GetCmds()[0].GetAlterTableCmd()
	switch cmd.GetSubtype() {
	case pganalyze.AlterTableType_AT_SetNotNull:
		return f.notNull("", cmd.GetName()), true, nil
	case pganalyze.AlterTableType_AT_AddConstraint:
		con := cmd.GetDef().GetConstraint()
		if con.GetSkipValidation() || con.GetIndexname() != "" {
			return RowCheck{}, false, nil
		}
		return f.constraint(con)
	case pganalyze.AlterTableType_AT_ValidateConstraint:
		if validatedDef == "" {
			return RowCheck{}, false, nil
		}
		declared, err := parseSingle(fmt.Sprintf("ALTER TABLE t ADD CONSTRAINT %s %s", QuoteIdent(cmd.GetName()), validatedDef))
		if err != nil {
			return RowCheck{}, false, fmt.Errorf("read definition %q constraint %s validates: %w", validatedDef, cmd.GetName(), err)
		}
		cmds := declared.GetAlterTableStmt().GetCmds()
		if len(cmds) != 1 {
			return RowCheck{}, false, nil
		}
		return f.constraint(cmds[0].GetAlterTableCmd().GetDef().GetConstraint())
	}
	return RowCheck{}, false, nil
}

// finder builds the queries that list the rows of one table breaking a rule.
type finder struct {
	schema string
	// table is the quoted, qualified table the rows live in.
	table string
	limit int
}

// constraint reads an added or validated constraint's rule.
func (f finder) constraint(con *pganalyze.Constraint) (RowCheck, bool, error) {
	switch con.GetContype() {
	case pganalyze.ConstrType_CONSTR_CHECK:
		return f.check(con), true, nil
	case pganalyze.ConstrType_CONSTR_FOREIGN:
		return f.foreignKey(con), true, nil
	case pganalyze.ConstrType_CONSTR_UNIQUE, pganalyze.ConstrType_CONSTR_PRIMARY:
		if con.GetIndexname() != "" {
			return RowCheck{}, false, nil
		}
		elements := make([]string, 0, len(con.GetKeys()))
		for _, key := range con.GetKeys() {
			elements = append(elements, QuoteIdent(key.GetString_().GetSval()))
		}
		check := RowCheck{Rule: RowRuleUnique, Constraint: con.GetConname()}
		check.Finder = f.duplicates(elements, "", con.GetNullsNotDistinct())
		return check, true, nil
	}
	return RowCheck{}, false, nil
}

// uniqueIndex reads a unique index's key. An element's explicit collation
// stays on it, since the collation decides which values are equal. An
// element with an operator class leaves the query out: the class can define
// its own equality, which no plain comparison reproduces.
func (f finder) uniqueIndex(idx *pganalyze.IndexStmt) RowCheck {
	check := RowCheck{Rule: RowRuleUnique, Constraint: idx.GetIdxname()}
	elements := make([]string, 0, len(idx.GetIndexParams()))
	for _, param := range idx.GetIndexParams() {
		elem := param.GetIndexElem()
		if len(elem.GetOpclass()) > 0 {
			return check
		}
		element := QuoteIdent(elem.GetName())
		if elem.GetName() == "" {
			expr, err := deparseExpr(elem.GetExpr())
			if err != nil {
				return check
			}
			element = "(" + expr + ")"
		}
		if collation := elem.GetCollation(); len(collation) > 0 {
			element += " COLLATE " + quotedNames(collation)
		}
		elements = append(elements, element)
	}
	predicate := ""
	if where := idx.GetWhereClause(); where != nil {
		expr, err := deparseExpr(where)
		if err != nil {
			return check
		}
		predicate = expr
	}
	check.Finder = f.duplicates(elements, predicate, idx.GetNullsNotDistinct())
	return check
}

// duplicates lists the key values more than one covered row holds. Unless
// the key treats NULLs as equal, a row with a NULL in its key duplicates
// nothing, so those rows are left out. It groups by position, so a key
// element that is a constant is grouped as the selected value rather than
// read as a position.
func (f finder) duplicates(elements []string, predicate string, nullsNotDistinct bool) string {
	if len(elements) == 0 {
		return ""
	}
	var filters []string
	if !nullsNotDistinct {
		for _, e := range elements {
			filters = append(filters, e+" IS NOT NULL")
		}
	}
	if predicate != "" {
		filters = append(filters, "("+predicate+")")
	}
	positions := make([]string, len(elements))
	for i := range elements {
		positions[i] = fmt.Sprint(i + 1)
	}
	return f.render(fmt.Sprintf("SELECT %s, count(*) FROM %s%s GROUP BY %s HAVING count(*) > 1 LIMIT %d",
		strings.Join(elements, ", "), f.table, where(filters), strings.Join(positions, ", "), f.limit))
}

// check reads a CHECK constraint. One that only tests a column for NULL is
// the helper a plan validates before SET NOT NULL, so it is that column's
// NOT NULL rule. A row breaks a CHECK only when the expression is false, not
// NULL, which NOT (expr) in a WHERE clause selects exactly.
func (f finder) check(con *pganalyze.Constraint) RowCheck {
	if column, ok := notNullTestColumn(con.GetRawExpr()); ok {
		return f.notNull(con.GetConname(), column)
	}
	check := RowCheck{Rule: RowRuleCheck, Constraint: con.GetConname()}
	expr, err := deparseExpr(con.GetRawExpr())
	if err != nil {
		return check
	}
	check.Finder = f.render(fmt.Sprintf("SELECT * FROM %s WHERE NOT (%s) LIMIT %d", f.table, expr, f.limit))
	return check
}

// notNull is the rule of a column becoming NOT NULL.
func (f finder) notNull(constraint, column string) RowCheck {
	return RowCheck{
		Rule:       RowRuleNotNull,
		Constraint: constraint,
		Column:     column,
		Finder:     f.render(fmt.Sprintf("SELECT * FROM %s WHERE %s IS NULL LIMIT %d", f.table, QuoteIdent(column), f.limit)),
	}
}

// foreignKey reads a foreign key. A row whose key holds a NULL is checked
// against no parent; under MATCH FULL a key of several columns that is only
// partly NULL is refused for that alone.
func (f finder) foreignKey(con *pganalyze.Constraint) RowCheck {
	columns := make([]string, 0, len(con.GetFkAttrs()))
	for _, attr := range con.GetFkAttrs() {
		columns = append(columns, "c."+QuoteIdent(attr.GetString_().GetSval()))
	}
	check := RowCheck{
		Rule:       RowRuleForeignKey,
		Constraint: con.GetConname(),
		MatchFull:  con.GetFkMatchtype() == "f" && len(columns) > 1,
	}
	parent, qualified := f.parentTable(con.GetPktable())
	check.Parent = parent
	refs := con.GetPkAttrs()
	if !qualified || len(columns) == 0 || len(refs) != len(columns) {
		return check
	}
	present := make([]string, len(columns))
	matches := make([]string, len(columns))
	for i, column := range columns {
		present[i] = column + " IS NOT NULL"
		matches[i] = fmt.Sprintf("p.%s = %s", QuoteIdent(refs[i].GetString_().GetSval()), column)
	}
	missing := fmt.Sprintf("%s AND NOT EXISTS (SELECT FROM %s p WHERE %s)",
		strings.Join(present, " AND "), parent, strings.Join(matches, " AND "))
	if check.MatchFull {
		missing = fmt.Sprintf("num_nulls(%s) BETWEEN 1 AND %d OR (%s)", strings.Join(columns, ", "), len(columns)-1, missing)
	}
	check.Finder = f.render(fmt.Sprintf("SELECT %s FROM %s c WHERE %s LIMIT %d", strings.Join(columns, ", "), f.table, missing, f.limit))
	return check
}

// parentTable renders the table a foreign key references and reports whether
// its schema is known. A name the definition qualifies is known. An
// unqualified one resolves on the table's schema and then public, so it is
// known only when those are the same schema.
func (f finder) parentTable(rel *pganalyze.RangeVar) (string, bool) {
	if rel.GetSchemaname() != "" {
		return qualifiedTable(rel.GetSchemaname(), rel.GetRelname()), true
	}
	if f.schema == "public" {
		return qualifiedTable(f.schema, rel.GetRelname()), true
	}
	return QuoteIdent(rel.GetRelname()), false
}

// render returns query as the deparser prints it, or nothing when it does
// not parse as one statement. Every finder goes through the grammar once
// more, so a query it hands out is one PostgreSQL reads.
func (f finder) render(query string) string {
	node, err := parseSingle(query)
	if err != nil {
		return ""
	}
	out, err := deparseOne(node)
	if err != nil {
		return ""
	}
	return out
}

// notNullTestColumn reports the column of an expression that is only
// "col IS NOT NULL".
func notNullTestColumn(expr *pganalyze.Node) (string, bool) {
	test := expr.GetNullTest()
	if test == nil || test.GetNulltesttype() != pganalyze.NullTestType_IS_NOT_NULL {
		return "", false
	}
	fields := test.GetArg().GetColumnRef().GetFields()
	if len(fields) != 1 || fields[0].GetString_() == nil {
		return "", false
	}
	return fields[0].GetString_().GetSval(), true
}

// errNoExpression is returned for an expression node that is absent.
var errNoExpression = errors.New("no expression")

// deparseExpr renders an expression through the deparser, as the WHERE
// clause of a SELECT it then strips.
func deparseExpr(expr *pganalyze.Node) (string, error) {
	if expr == nil {
		return "", errNoExpression
	}
	sql, err := deparseOne(&pganalyze.Node{Node: &pganalyze.Node_SelectStmt{
		SelectStmt: &pganalyze.SelectStmt{WhereClause: expr},
	}})
	if err != nil {
		return "", err
	}
	rendered, ok := strings.CutPrefix(sql, "SELECT WHERE ")
	if !ok {
		return "", fmt.Errorf("deparsed expression %q has no WHERE clause", sql)
	}
	return rendered, nil
}

// qualifiedTable quotes table, qualified by schema when there is one.
func qualifiedTable(schema, table string) string {
	if schema == "" {
		return QuoteIdent(table)
	}
	return QuoteIdent(schema) + "." + QuoteIdent(table)
}

// quotedNames quotes each part of a possibly qualified name.
func quotedNames(nodes []*pganalyze.Node) string {
	parts := make([]string, 0, len(nodes))
	for _, n := range nodes {
		parts = append(parts, QuoteIdent(n.GetString_().GetSval()))
	}
	return strings.Join(parts, ".")
}

// where renders filters as a WHERE clause, or nothing when there are none.
func where(filters []string) string {
	if len(filters) == 0 {
		return ""
	}
	return " WHERE " + strings.Join(filters, " AND ")
}
