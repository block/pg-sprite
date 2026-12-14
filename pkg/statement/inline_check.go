package statement

import (
	"errors"
	"fmt"
	"maps"
	"slices"

	pganalyze "github.com/pganalyze/pg_query_go/v6"
)

// ErrInlineCheckNotSplittable is returned when a statement is not one
// ALTER TABLE ... ADD COLUMN whose only inline constraints are plain CHECKs,
// the one shape SplitInlineChecks rewrites.
var ErrInlineCheckNotSplittable = errors.New("statement is not a lone ADD COLUMN whose only inline constraints are plain CHECKs")

// InlineCheckSplit is a lone ADD COLUMN with inline CHECKs taken apart into
// the steps that add the column with each check unvalidated, then validate
// each check online.
type InlineCheckSplit struct {
	// AddColumnAndChecks is one ALTER TABLE that adds the column without its
	// inline CHECKs, every other clause of the column kept as written, and
	// then adds each check as ADD CONSTRAINT ... CHECK (...) NOT VALID, in
	// the order the column declares them. As one statement it commits whole
	// or not at all, so the column never stands without its checks.
	AddColumnAndChecks string
	// Validate validates each check, in the same order.
	Validate []string
	// Constraints are the checks' names, in the same order: the name the
	// statement states, or for an unnamed check the name PostgreSQL would
	// give it.
	Constraints []string
}

// SplitInlineChecks takes apart a single-command ALTER TABLE ... ADD COLUMN
// whose inline constraints, beside its DEFAULT, NULL, and NOT NULL, are
// CHECKs alone. It comes back as one ALTER TABLE that adds the column
// without them and each check as ADD CONSTRAINT ... NOT VALID, then a
// VALIDATE CONSTRAINT per check, reusing the statement's relation, as
// written, and each check's expression node unchanged.
//
// PostgreSQL names an unnamed inline CHECK the way it names an unnamed ADD
// CHECK: after the table, and after the column only when the expression
// reads exactly that one (defaultConstraintName), passing over the names
// naming.Taken holds and the names it gave the column's earlier checks.
// The column itself is not on the live table yet, so it is added to
// naming.Columns when those are known. Two checks that would end up under
// one name are refused: PostgreSQL refuses the submitted statement too. A
// check the server cannot add — an expression that names no column, a type
// error, a stated name the table already uses — fails the first statement,
// which then adds nothing, as the submitted statement would.
//
// Refused with ErrInlineCheckNotSplittable: more than one command, an
// inline UNIQUE, PRIMARY KEY, or REFERENCES, which need an index build or
// another table's lock the split does not carry, a CHECK marked NO INHERIT
// or NOT VALID, a DEFERRABLE or INITIALLY clause, and ADD COLUMN IF NOT
// EXISTS, which adds no check when the column is already there while the
// split's ADD CONSTRAINT would still add it to that column.
func SplitInlineChecks(sql string, naming ConstraintNaming) (InlineCheckSplit, error) {
	node, err := parseSingle(sql)
	if err != nil {
		return InlineCheckSplit{}, err
	}
	alter := node.GetAlterTableStmt()
	if alter == nil || alter.GetObjtype() != pganalyze.ObjectType_OBJECT_TABLE || len(alter.GetCmds()) != 1 {
		return InlineCheckSplit{}, ErrInlineCheckNotSplittable
	}
	cmd := alter.GetCmds()[0].GetAlterTableCmd()
	column := cmd.GetDef().GetColumnDef()
	if cmd.GetSubtype() != pganalyze.AlterTableType_AT_AddColumn || column == nil || cmd.GetMissingOk() {
		return InlineCheckSplit{}, ErrInlineCheckNotSplittable
	}
	kept, checks, err := separateInlineChecks(column.GetConstraints())
	if err != nil {
		return InlineCheckSplit{}, err
	}
	if len(checks) == 0 {
		return InlineCheckSplit{}, ErrInlineCheckNotSplittable
	}
	column.Constraints = kept
	split := InlineCheckSplit{}
	cmds := []*pganalyze.AlterTableCmd{cmd}

	naming = withAddedColumn(naming, column.GetColname())
	table := alter.GetRelation().GetRelname()
	for _, con := range checks {
		if con.GetConname() == "" {
			con.Conname = defaultConstraintName(table, con, naming)
		}
		if slices.Contains(split.Constraints, con.GetConname()) {
			return InlineCheckSplit{}, fmt.Errorf("%w: two checks of column %s take the name %q", ErrInlineCheckNotSplittable, column.GetColname(), con.GetConname())
		}
		naming.Taken[con.GetConname()] = true
		split.Constraints = append(split.Constraints, con.GetConname())
		con.SkipValidation = true
		con.InitiallyValid = false
		cmds = append(cmds, &pganalyze.AlterTableCmd{
			Subtype:  pganalyze.AlterTableType_AT_AddConstraint,
			Def:      &pganalyze.Node{Node: &pganalyze.Node_Constraint{Constraint: con}},
			Behavior: pganalyze.DropBehavior_DROP_RESTRICT,
		})
		validate, err := deparseOne(alterTableCommand(alter, &pganalyze.AlterTableCmd{
			Subtype:  pganalyze.AlterTableType_AT_ValidateConstraint,
			Name:     con.GetConname(),
			Behavior: pganalyze.DropBehavior_DROP_RESTRICT,
		}))
		if err != nil {
			return InlineCheckSplit{}, fmt.Errorf("deparse validation of inline check %q of column %s: %w", con.GetConname(), column.GetColname(), err)
		}
		split.Validate = append(split.Validate, validate)
	}
	if split.AddColumnAndChecks, err = deparseOne(alterTableCommand(alter, cmds...)); err != nil {
		return InlineCheckSplit{}, fmt.Errorf("deparse column %s with its inline checks NOT VALID: %w", column.GetColname(), err)
	}
	return split, nil
}

// separateInlineChecks splits a column's inline constraints into the ones
// the ADD COLUMN keeps and its plain CHECKs, refusing any constraint the
// split does not carry.
func separateInlineChecks(constraints []*pganalyze.Node) (kept []*pganalyze.Node, checks []*pganalyze.Constraint, err error) {
	for _, c := range constraints {
		con := c.GetConstraint()
		switch con.GetContype() {
		case pganalyze.ConstrType_CONSTR_DEFAULT, pganalyze.ConstrType_CONSTR_NULL, pganalyze.ConstrType_CONSTR_NOTNULL:
			kept = append(kept, c)
		case pganalyze.ConstrType_CONSTR_CHECK:
			if con.GetIsNoInherit() || con.GetSkipValidation() || con.GetDeferrable() || con.GetInitdeferred() {
				return nil, nil, fmt.Errorf("%w: a CHECK marked NO INHERIT, NOT VALID, or DEFERRABLE", ErrInlineCheckNotSplittable)
			}
			checks = append(checks, con)
		default:
			// UNIQUE, PRIMARY KEY, REFERENCES, identity, generated, and the
			// DEFERRABLE / INITIALLY attributes.
			return nil, nil, fmt.Errorf("%w: inline %s", ErrInlineCheckNotSplittable, con.GetContype())
		}
	}
	return kept, checks, nil
}

// withAddedColumn returns naming with column among the known columns, when
// any are known, and with a Taken set of its own the split may add to.
func withAddedColumn(naming ConstraintNaming, column string) ConstraintNaming {
	out := ConstraintNaming{Taken: maps.Clone(naming.Taken)}
	if out.Taken == nil {
		out.Taken = map[string]bool{}
	}
	if naming.Columns != nil {
		out.Columns = maps.Clone(naming.Columns)
		out.Columns[column] = true
	}
	return out
}

// alterTableCommand is an ALTER TABLE on alter's relation, as written, with
// alter's IF EXISTS, carrying cmds in order.
func alterTableCommand(alter *pganalyze.AlterTableStmt, cmds ...*pganalyze.AlterTableCmd) *pganalyze.Node {
	nodes := make([]*pganalyze.Node, 0, len(cmds))
	for _, cmd := range cmds {
		nodes = append(nodes, &pganalyze.Node{Node: &pganalyze.Node_AlterTableCmd{AlterTableCmd: cmd}})
	}
	return &pganalyze.Node{Node: &pganalyze.Node_AlterTableStmt{AlterTableStmt: &pganalyze.AlterTableStmt{
		Relation:  alter.GetRelation(),
		Objtype:   pganalyze.ObjectType_OBJECT_TABLE,
		MissingOk: alter.GetMissingOk(),
		Cmds:      nodes,
	}}}
}
