package statement

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	pganalyze "github.com/pganalyze/pg_query_go/v6"
	pgquery "github.com/wasilibs/go-pgquery"
)

// foreignKeyConstraints returns the CREATE TABLE's foreign-key constraints in
// both grammar forms: the table-constraint FOREIGN KEY ... REFERENCES and the
// column-constraint REFERENCES. This inspects constraint kinds only — no
// semantics are derived.
func foreignKeyConstraints(create *pganalyze.CreateStmt) []*pganalyze.Constraint {
	var fks []*pganalyze.Constraint
	for _, elt := range create.GetTableElts() {
		if con := elt.GetConstraint(); con != nil && con.GetContype() == pganalyze.ConstrType_CONSTR_FOREIGN {
			fks = append(fks, con)
		}
		for _, c := range elt.GetColumnDef().GetConstraints() {
			if con := c.GetConstraint(); con != nil && con.GetContype() == pganalyze.ConstrType_CONSTR_FOREIGN {
				fks = append(fks, con)
			}
		}
	}
	return fks
}

// referencedTables returns the distinct tables the CREATE TABLE's foreign
// keys reference, each list sorted: the unqualified ones, which live in the
// target schema, without the table itself, since a self-reference binds to
// the table the desired file creates; and the schema-qualified ones, which
// name a table in another schema. Admitting a qualified reference here does
// not admit it into a plan: the scratch build refuses one unless the caller
// names its schema as one a foreign key may reach (see
// schemadiff.DesiredOptions). A reference into a system schema is refused
// here with ErrForeignKeyIntoSystemSchema, whatever the caller allows.
func referencedTables(create *pganalyze.CreateStmt) ([]string, []TableName, error) {
	table := create.GetRelation().GetRelname()
	var names []string
	var foreign []TableName
	for _, con := range foreignKeyConstraints(create) {
		ref := con.GetPktable()
		if schema := ref.GetSchemaname(); schema != "" {
			if SystemSchema(schema) {
				return nil, nil, fmt.Errorf("%w: foreign key on %q references %s.%s",
					ErrForeignKeyIntoSystemSchema, table, schema, ref.GetRelname())
			}
			name := TableName{Schema: schema, Name: ref.GetRelname()}
			if !slices.Contains(foreign, name) {
				foreign = append(foreign, name)
			}
			continue
		}
		if ref.GetRelname() == table || slices.Contains(names, ref.GetRelname()) {
			continue
		}
		names = append(names, ref.GetRelname())
	}
	slices.Sort(names)
	slices.SortFunc(foreign, compareTableNames)
	return names, foreign, nil
}

func compareTableNames(a, b TableName) int {
	if c := strings.Compare(a.Schema, b.Schema); c != 0 {
		return c
	}
	return strings.Compare(a.Name, b.Name)
}

// SystemSchema reports whether schema is one the server keeps for itself:
// pg_catalog, information_schema, pg_toast, or a session's temporary schema
// (pg_temp_N) or its TOAST schema (pg_toast_temp_N). No foreign key in a
// desired file may reference a table in one.
func SystemSchema(schema string) bool {
	switch schema {
	case "pg_catalog", "information_schema", "pg_toast", "pg_temp":
		return true
	}
	return strings.HasPrefix(schema, "pg_temp_") || strings.HasPrefix(schema, "pg_toast_temp_")
}

// ForeignKeyClause is what an ADD CONSTRAINT ... FOREIGN KEY declares, as
// the statement spells it. Match, OnUpdate, and OnDelete hold the one-letter
// codes the grammar and pg_constraint share, with the grammar's defaults
// filled in when the statement says nothing: Match is "s" (SIMPLE), "f"
// (FULL), or "p" (PARTIAL); an action is "a" (NO ACTION), "r" (RESTRICT),
// "c" (CASCADE), "n" (SET NULL), or "d" (SET DEFAULT).
type ForeignKeyClause struct {
	// Columns are the referencing columns, in order.
	Columns []string
	// RefSchema and RefTable name the referenced table; RefSchema is empty
	// when the statement does not qualify it.
	RefSchema string
	RefTable  string
	// RefColumns are the referenced columns, in order; empty when the
	// statement leaves them to the referenced table's primary key.
	RefColumns []string
	Match      string
	OnUpdate   string
	OnDelete   string
	// DeleteSetColumns are the columns of an ON DELETE SET NULL (...) or
	// SET DEFAULT (...) column list; empty when there is none.
	DeleteSetColumns []string
	// Deferrable and InitiallyDeferred are the constraint's DEFERRABLE and
	// INITIALLY DEFERRED.
	Deferrable        bool
	InitiallyDeferred bool
}

// foreignKeyClause reads the FOREIGN KEY's columns, referenced side,
// actions, and deferrability.
func foreignKeyClause(con *pganalyze.Constraint) *ForeignKeyClause {
	fk := &ForeignKeyClause{
		RefSchema:         con.GetPktable().GetSchemaname(),
		RefTable:          con.GetPktable().GetRelname(),
		Match:             con.GetFkMatchtype(),
		OnUpdate:          con.GetFkUpdAction(),
		OnDelete:          con.GetFkDelAction(),
		Deferrable:        con.GetDeferrable(),
		InitiallyDeferred: con.GetInitdeferred(),
	}
	for _, n := range con.GetFkAttrs() {
		fk.Columns = append(fk.Columns, n.GetString_().GetSval())
	}
	for _, n := range con.GetPkAttrs() {
		fk.RefColumns = append(fk.RefColumns, n.GetString_().GetSval())
	}
	for _, n := range con.GetFkDelSetCols() {
		fk.DeleteSetColumns = append(fk.DeleteSetColumns, n.GetString_().GetSval())
	}
	return fk
}

// QualifyForeignKeyReferences returns an ALTER TABLE statement with every
// unqualified table its added foreign keys reference qualified by schema. A
// planned foreign-key add names its referenced table as the desired file
// does, unqualified, which resolves through the search_path of whatever
// session runs it; the referenced table lives in the target schema, so the
// plan names it there and the statement binds the same table wherever it
// runs. An already-qualified reference is left as written. Like Qualify,
// this touches qualification only.
func QualifyForeignKeyReferences(sql, schema string) (string, error) {
	tree, err := pgquery.Parse(sql)
	if err != nil {
		return "", fmt.Errorf("parse statement to qualify foreign-key references: %w", err)
	}
	if n := len(tree.GetStmts()); n != 1 {
		return "", fmt.Errorf("%w: got %d", ErrNotOneStatement, n)
	}
	node := tree.GetStmts()[0].GetStmt()
	alter := node.GetAlterTableStmt()
	if alter == nil {
		return "", ErrDisallowedStatement
	}
	for _, c := range alter.GetCmds() {
		cmd := c.GetAlterTableCmd()
		if cmd.GetSubtype() != pganalyze.AlterTableType_AT_AddConstraint {
			continue
		}
		con := cmd.GetDef().GetConstraint()
		if con.GetContype() != pganalyze.ConstrType_CONSTR_FOREIGN || con.GetPktable() == nil {
			continue
		}
		if con.GetPktable().GetSchemaname() == "" {
			con.GetPktable().Schemaname = schema
		}
	}
	return deparseOne(node)
}

// RetargetForeignKeyReferences returns the CREATE TABLE statement sql with
// each foreign key that references a table in one of the schemas keyed in
// schemas pointed at the same table name in the schema it maps to; every
// other reference is left as written. The scratch build uses it to bind a
// desired file's reference into another schema to the stand-in it creates
// for that schema's table, so the build never locks the live table. Like
// Qualify, this touches qualification only.
func RetargetForeignKeyReferences(sql string, schemas map[string]string) (string, error) {
	node, err := parseSingle(sql)
	if err != nil {
		return "", fmt.Errorf("parse statement to retarget foreign-key references: %w", err)
	}
	create := node.GetCreateStmt()
	if create == nil {
		return "", ErrDisallowedStatement
	}
	for _, con := range foreignKeyConstraints(create) {
		ref := con.GetPktable()
		if to, ok := schemas[ref.GetSchemaname()]; ok && ref.GetSchemaname() != "" {
			ref.Schemaname = to
		}
	}
	return deparseOne(node)
}

// ForeignKeyReferencedTables returns the tables the foreign keys a CREATE
// TABLE declares, or an ALTER TABLE adds, reference, each as the statement
// spells it, in statement order without repeats, and none for any other
// statement. Both grammar forms count: a table constraint FOREIGN KEY and a
// column's inline REFERENCES. Creating or adding a foreign key locks the
// referenced table as well as the table it is on.
func ForeignKeyReferencedTables(sql string) ([]TableName, error) {
	node, err := parseSingle(sql)
	if err != nil {
		return nil, err
	}
	var tables []TableName
	add := func(con *pganalyze.Constraint) {
		if con == nil || con.GetContype() != pganalyze.ConstrType_CONSTR_FOREIGN || con.GetPktable() == nil {
			return
		}
		ref := TableName{Schema: con.GetPktable().GetSchemaname(), Name: con.GetPktable().GetRelname()}
		if !slices.Contains(tables, ref) {
			tables = append(tables, ref)
		}
	}
	if create := node.GetCreateStmt(); create != nil {
		for _, con := range foreignKeyConstraints(create) {
			add(con)
		}
		return tables, nil
	}
	for _, c := range node.GetAlterTableStmt().GetCmds() {
		cmd := c.GetAlterTableCmd()
		switch cmd.GetSubtype() {
		case pganalyze.AlterTableType_AT_AddConstraint:
			add(cmd.GetDef().GetConstraint())
		case pganalyze.AlterTableType_AT_AddColumn:
			for _, inline := range cmd.GetDef().GetColumnDef().GetConstraints() {
				add(inline.GetConstraint())
			}
		}
	}
	return tables, nil
}

// ErrForeignKeyReferenceNotFound is returned when a foreign-key definition
// does not reference a table qualified by the schema it is asked to
// retarget from.
var ErrForeignKeyReferenceNotFound = errors.New("foreign-key definition does not reference a table in the expected schema")

// RetargetForeignKeyDefinition returns def, one foreign-key constraint
// definition as pg_get_constraintdef prints it, with the schema qualifying
// its referenced table changed from from to to. to is spliced in as given,
// so the caller spells it as the server would print it. The parser locates
// the reference; every other byte of def is kept as printed, so the result
// still compares equal to the server's own print of the same key. def must
// reference a table qualified by from, printed unquoted. Like Qualify, this
// touches qualification only.
func RetargetForeignKeyDefinition(def, from, to string) (string, error) {
	const prefix = "ALTER TABLE t ADD "
	node, err := parseSingle(prefix + def)
	if err != nil {
		return "", fmt.Errorf("parse foreign-key definition to retarget its reference: %w", err)
	}
	cmds := node.GetAlterTableStmt().GetCmds()
	if len(cmds) != 1 {
		return "", fmt.Errorf("%w: %s", ErrForeignKeyReferenceNotFound, def)
	}
	con := cmds[0].GetAlterTableCmd().GetDef().GetConstraint()
	if con.GetContype() != pganalyze.ConstrType_CONSTR_FOREIGN || con.GetPktable().GetSchemaname() != from {
		return "", fmt.Errorf("%w: %s", ErrForeignKeyReferenceNotFound, def)
	}
	at := int(con.GetPktable().GetLocation()) - len(prefix)
	if at < 0 || !strings.HasPrefix(def[at:], from+".") {
		return "", fmt.Errorf("%w: %s", ErrForeignKeyReferenceNotFound, def)
	}
	return def[:at] + to + def[at+len(from):], nil
}
