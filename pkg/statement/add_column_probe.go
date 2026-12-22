package statement

import (
	"errors"
	"fmt"
	"slices"

	pganalyze "github.com/pganalyze/pg_query_go/v6"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// ErrRepeatedAddColumn means an ALTER TABLE adds the same column name in
// more than one subcommand. Each addition can rewrite the table or not on
// its own terms, so one proof cannot stand for both.
var ErrRepeatedAddColumn = errors.New("the statement adds the same column more than once")

// AddColumnProbe is the probe for one ADD COLUMN: SQL adds the same column
// to the probe table, and IfNotExists records that the subcommand is
// skipped when the column already exists. StoreSQL adds the column to the
// probe table with its type alone and then sets its DEFAULT, if it has
// one, in the same statement. PostgreSQL stores a default set that way
// without evaluating it, so the probe can read what the default calls
// before SQL evaluates it. HasDefault records that the column has a
// DEFAULT of its own, which replaces any default its domain declares.
type AddColumnProbe struct {
	SQL         string
	StoreSQL    string
	HasDefault  bool
	IfNotExists bool
}

// AddColumnProof is what the server proved about adding one column to a
// table by its probe: whether the table is rewritten, and if so what
// rewrites it.
type AddColumnProof string

const (
	// AddColumnInPlace means the column is added without rewriting the table;
	// any default it has is stored in the catalog.
	AddColumnInPlace AddColumnProof = "in-place"
	// AddColumnInPlaceScans means the column is added without rewriting the
	// table, but PostgreSQL still reads every row to check the column's NOT
	// NULL: no default fills the rows the table already has, so the server
	// must prove none of them exists.
	AddColumnInPlaceScans AddColumnProof = "in-place-scans"
	// AddColumnInPlaceRunsUserCode means the column is added without
	// rewriting the table, but adding it evaluates something defined
	// outside PostgreSQL's built-in catalog: a domain's default or checks,
	// or a function, cast, or operator its default resolves to. That code
	// runs once under the table's lock and can read any table, so the
	// cost of adding the column is not proven independent of the table.
	AddColumnInPlaceRunsUserCode AddColumnProof = "in-place-runs-user-code"
	// AddColumnDefaultRewrites means the table is rewritten to compute the
	// column's default for every row; the column's type alone adds in
	// place.
	AddColumnDefaultRewrites AddColumnProof = "default-rewrites"
	// AddColumnTypeRewrites means the column's type alone rewrites the table,
	// because a domain with constraints is checked against every row.
	AddColumnTypeRewrites AddColumnProof = "type-rewrites"
	// AddColumnUnproven means the proof needed a lock another session held, so
	// the server answered neither way.
	AddColumnUnproven AddColumnProof = "unproven"
	// AddColumnDefaultNotProbed means the column's default calls something
	// that can read data: anything a user defined other than an enum, or a
	// built-in that is STABLE for any reason but date and time arithmetic,
	// such as table_to_xml or current_setting. The proof never evaluates
	// such a default, since it would run on the live database under the
	// engine's role while the change is only being planned, so whether it
	// rewrites the table is not proven. The column's type alone was proven
	// to add in place; a type that rewrites is AddColumnTypeRewrites.
	AddColumnDefaultNotProbed AddColumnProof = "default-not-probed"
)

// AddColumnProbes returns, for each ADD COLUMN of an ALTER TABLE, a
// single-command ALTER TABLE that adds the same column to schema.table,
// keyed by column name. A probe keeps everything that decides whether the
// server rewrites the table to add the column, or refuses it for leaving
// an existing row NULL: its type and collation, its DEFAULT, NOT NULL, and
// identity. An inline PRIMARY KEY becomes the NOT NULL it implies. The
// probe drops the inline CHECK, UNIQUE, REFERENCES, and EXCLUDE
// constraints and the rest of a PRIMARY KEY, which scan the table or build
// an index but never rewrite it, and which a probe table cannot always
// carry, and an identity's SEQUENCE NAME, so the probe's sequence is
// created beside the probe table rather than in the named schema. A
// generated column gets no probe: the planner routes it by its generation
// alone, and its expression may name a column the same change adds, which
// the probe table does not have. Each probe also carries the statement
// that stores the column's default on the probe table without evaluating
// it (AddColumnProbe.StoreSQL). A statement other than ALTER TABLE
// returns ErrNotAlterTable, and one that adds a column name twice returns
// ErrRepeatedAddColumn; an ALTER TABLE that adds no column, or only
// generated ones, returns an empty map.
//
// newTypes names types the same change creates, or adds labels to, before
// sql runs, which the probe creates beside the probe table, its copy hiding
// a live type of the same name. A column whose type names one of them in
// the altered table's schema is probed with the bare name, the only one
// that resolves to the probe's copy.
func AddColumnProbes(sql, schema, table string, newTypes ...string) (map[string]AddColumnProbe, error) {
	node, err := parseSingle(sql)
	if err != nil {
		return nil, err
	}
	alter := node.GetAlterTableStmt()
	if alter == nil || alter.GetRelation() == nil {
		return nil, ErrNotAlterTable
	}
	probes := make(map[string]AddColumnProbe)
	added := make(map[string]bool)
	for _, raw := range alter.GetCmds() {
		cmd := raw.GetAlterTableCmd()
		if cmd.GetSubtype() != pganalyze.AlterTableType_AT_AddColumn {
			continue
		}
		def := cmd.GetDef().GetColumnDef()
		if def == nil {
			return nil, fmt.Errorf("ADD COLUMN without a column definition in %q", sql)
		}
		if added[def.GetColname()] {
			return nil, fmt.Errorf("%w: column %q in %q", ErrRepeatedAddColumn, def.GetColname(), sql)
		}
		added[def.GetColname()] = true
		if generated(def) {
			continue
		}
		kept := make([]*pganalyze.Node, 0, len(def.GetConstraints()))
		for _, c := range def.GetConstraints() {
			if c.GetConstraint().GetContype() == pganalyze.ConstrType_CONSTR_PRIMARY {
				kept = append(kept, notNullConstraint())
				continue
			}
			if !decidesRewrite(c.GetConstraint().GetContype()) {
				continue
			}
			if c.GetConstraint().GetContype() == pganalyze.ConstrType_CONSTR_IDENTITY {
				withoutSequenceName(c.GetConstraint())
			}
			kept = append(kept, c)
		}
		def.Constraints = kept
		unqualifyNewType(def.GetTypeName(), alter.GetRelation().GetSchemaname(), newTypes)
		store, hasDefault, err := storeDefaultProbe(def, alter, schema, table)
		if err != nil {
			return nil, err
		}
		probe := &pganalyze.Node{Node: &pganalyze.Node_AlterTableStmt{AlterTableStmt: &pganalyze.AlterTableStmt{
			Relation: &pganalyze.RangeVar{Schemaname: schema, Relname: table, Inh: true, Relpersistence: "p"},
			Cmds:     []*pganalyze.Node{raw},
			Objtype:  alter.GetObjtype(),
		}}}
		out, err := deparseOne(probe)
		if err != nil {
			return nil, fmt.Errorf("deparse the probe for column %q: %w", def.GetColname(), err)
		}
		probes[def.GetColname()] = AddColumnProbe{SQL: out, StoreSQL: store, HasDefault: hasDefault, IfNotExists: cmd.GetMissingOk()}
	}
	return probes, nil
}

// storeDefaultProbe builds the statement that adds def's column to
// schema.table without evaluating its DEFAULT, and reports whether def has
// one. The statement adds the column with its type and collation and then
// sets the default in an ALTER COLUMN ... SET DEFAULT: setting a default
// stores it without evaluating it, unlike adding a column with it.
//
// Two more things would run code while the statement is analyzed, and the
// stored copy avoids both, since what the probe reads from it is only
// what the default calls and which types it uses:
//
//   - Adding a column with no default of its own evaluates its domain's
//     default, if it has one. The column is added with a NULL of its type
//     behind a volatile condition instead, which PostgreSQL never
//     evaluates for a table with no rows, and which the default set after
//     it replaces, as the column's own default replaces the domain's.
//   - PostgreSQL converts a string literal to the type it resolves to while
//     it analyzes the statement, and the input of an array, row, or range
//     type runs the checks of a domain inside it on the literal's value.
//     The stored copy spells every string literal as NULL. A literal of
//     unknown type resolves the same whatever it spells, so the copy calls
//     the same functions and uses the same types, and converting a NULL
//     runs no input function.
func storeDefaultProbe(def *pganalyze.ColumnDef, alter *pganalyze.AlterTableStmt, schema, table string) (string, bool, error) {
	var setDefault *pganalyze.Node
	for _, c := range def.GetConstraints() {
		if c.GetConstraint().GetContype() == pganalyze.ConstrType_CONSTR_DEFAULT {
			setDefault = c.GetConstraint().GetRawExpr()
		}
	}
	if setDefault == nil {
		store, err := addColumnWithDefault(def, alter, schema, table, nil, nil)
		return store, false, err
	}
	placeholder, err := volatileNull(def.GetTypeName())
	if err != nil {
		return "", false, err
	}
	shape, err := stringLiteralsAsNull(setDefault)
	if err != nil {
		return "", false, err
	}
	store, err := addColumnWithDefault(def, alter, schema, table, placeholder, shape)
	if err != nil {
		return "", false, err
	}
	return store, true, nil
}

// stringLiteralsAsNull returns a copy of expr with every string literal
// replaced by NULL.
func stringLiteralsAsNull(expr *pganalyze.Node) (*pganalyze.Node, error) {
	shape, ok := proto.Clone(expr).(*pganalyze.Node)
	if !ok {
		return nil, fmt.Errorf("copy the default expression: got %T", proto.Clone(expr))
	}
	walkMessages(shape.ProtoReflect(), func(msg protoreflect.Message) bool {
		if literal, ok := msg.Interface().(*pganalyze.A_Const); ok && literal.GetSval() != nil {
			literal.Val = nil
			literal.Isnull = true
		}
		return true
	})
	return shape, nil
}

// addColumnWithDefault deparses an ALTER TABLE that adds def's column to
// schema.table with its type and collation, with addDefault as its DEFAULT
// when it is not nil, followed by an ALTER COLUMN ... SET DEFAULT to
// setDefault when that is not nil.
func addColumnWithDefault(def *pganalyze.ColumnDef, alter *pganalyze.AlterTableStmt, schema, table string, addDefault, setDefault *pganalyze.Node) (string, error) {
	column := &pganalyze.ColumnDef{
		Colname:    def.GetColname(),
		TypeName:   def.GetTypeName(),
		CollClause: def.GetCollClause(),
		IsLocal:    true,
	}
	if addDefault != nil {
		column.Constraints = []*pganalyze.Node{{Node: &pganalyze.Node_Constraint{Constraint: &pganalyze.Constraint{
			Contype: pganalyze.ConstrType_CONSTR_DEFAULT,
			RawExpr: addDefault,
		}}}}
	}
	cmds := []*pganalyze.Node{{Node: &pganalyze.Node_AlterTableCmd{AlterTableCmd: &pganalyze.AlterTableCmd{
		Subtype:  pganalyze.AlterTableType_AT_AddColumn,
		Def:      &pganalyze.Node{Node: &pganalyze.Node_ColumnDef{ColumnDef: column}},
		Behavior: pganalyze.DropBehavior_DROP_RESTRICT,
	}}}}
	if setDefault != nil {
		cmds = append(cmds, &pganalyze.Node{Node: &pganalyze.Node_AlterTableCmd{AlterTableCmd: &pganalyze.AlterTableCmd{
			Subtype:  pganalyze.AlterTableType_AT_ColumnDefault,
			Name:     def.GetColname(),
			Def:      setDefault,
			Behavior: pganalyze.DropBehavior_DROP_RESTRICT,
		}}})
	}
	out, err := deparseOne(&pganalyze.Node{Node: &pganalyze.Node_AlterTableStmt{AlterTableStmt: &pganalyze.AlterTableStmt{
		Relation: &pganalyze.RangeVar{Schemaname: schema, Relname: table, Inh: true, Relpersistence: "p"},
		Cmds:     cmds,
		Objtype:  alter.GetObjtype(),
	}}})
	if err != nil {
		return "", fmt.Errorf("deparse the default store probe for column %q: %w", def.GetColname(), err)
	}
	return out, nil
}

// volatileNullTemplate is a NULL of a placeholder type behind a volatile
// condition; volatileNull swaps in the column's type.
const volatileNullTemplate = "SELECT CASE WHEN pg_catalog.random() >= 0 THEN NULL::pg_catalog.int4 END"

// volatileNull returns the expression CASE WHEN pg_catalog.random() >= 0
// THEN NULL::typ END: a NULL of the column's type that PostgreSQL treats
// as volatile, so adding a column with it as the default evaluates
// nothing on a table with no rows.
func volatileNull(typ *pganalyze.TypeName) (*pganalyze.Node, error) {
	node, err := parseSingle(volatileNullTemplate)
	if err != nil {
		return nil, fmt.Errorf("parse the volatile NULL placeholder: %w", err)
	}
	expr := node.GetSelectStmt().GetTargetList()[0].GetResTarget().GetVal()
	cast := expr.GetCaseExpr().GetArgs()[0].GetCaseWhen().GetResult().GetTypeCast()
	if cast == nil {
		return nil, errors.New("the volatile NULL placeholder has no cast to replace")
	}
	cast.TypeName = typ
	return expr, nil
}

// unqualifyNewType drops the schema from typ when it names one of
// newTypes in schema, the altered table's schema.
func unqualifyNewType(typ *pganalyze.TypeName, schema string, newTypes []string) {
	names := typ.GetNames()
	if schema == "" || len(names) != 2 {
		return
	}
	if names[0].GetString_().GetSval() == schema && slices.Contains(newTypes, names[1].GetString_().GetSval()) {
		typ.Names = names[1:]
	}
}

// notNullConstraint is an inline NOT NULL column constraint.
func notNullConstraint() *pganalyze.Node {
	return &pganalyze.Node{Node: &pganalyze.Node_Constraint{Constraint: &pganalyze.Constraint{
		Contype: pganalyze.ConstrType_CONSTR_NOTNULL,
	}}}
}

// withoutSequenceName removes the SEQUENCE NAME option from an identity
// constraint, leaving the sequence parameters that the column's values
// depend on.
func withoutSequenceName(c *pganalyze.Constraint) {
	kept := make([]*pganalyze.Node, 0, len(c.GetOptions()))
	for _, opt := range c.GetOptions() {
		if opt.GetDefElem().GetDefname() == "sequence_name" {
			continue
		}
		kept = append(kept, opt)
	}
	c.Options = kept
}

// decidesRewrite reports whether an inline column constraint is one that
// can make adding the column rewrite the table.
func decidesRewrite(kind pganalyze.ConstrType) bool {
	switch kind {
	case pganalyze.ConstrType_CONSTR_DEFAULT,
		pganalyze.ConstrType_CONSTR_IDENTITY,
		pganalyze.ConstrType_CONSTR_NOTNULL,
		pganalyze.ConstrType_CONSTR_NULL:
		return true
	default:
		return false
	}
}

// generated reports whether a column definition is a generated column.
func generated(def *pganalyze.ColumnDef) bool {
	for _, c := range def.GetConstraints() {
		if c.GetConstraint().GetContype() == pganalyze.ConstrType_CONSTR_GENERATED {
			return true
		}
	}
	return false
}
