package statement

import (
	"fmt"

	pganalyze "github.com/pganalyze/pg_query_go/v6"
)

// ExpressionProbe is the probe for one subcommand that stores an expression
// in the catalog without reading the table's rows: SQL runs the same
// subcommand against the probe table. Column names the column a SET DEFAULT
// sets, and is empty for an ADD CONSTRAINT ... CHECK, whose Constraint is
// the name the statement gives it, empty when it gives none.
type ExpressionProbe struct {
	Column     string
	Constraint string
	SQL        string
}

// ExpressionProbes returns, for each SET DEFAULT and ADD CONSTRAINT ...
// CHECK subcommand of the ALTER TABLE in sql, the same subcommand alone
// against schema.table, in the order the statement lists them. The probe
// table is a column-for-column copy of the statement's table, so each
// subcommand resolves its column, its types, and its functions the way the
// statement does. Other subcommands get no probe. A statement other than
// ALTER TABLE returns ErrNotAlterTable.
func ExpressionProbes(sql, schema, table string) ([]ExpressionProbe, error) {
	node, err := parseSingle(sql)
	if err != nil {
		return nil, err
	}
	alter := node.GetAlterTableStmt()
	if alter == nil || alter.GetRelation() == nil {
		return nil, ErrNotAlterTable
	}
	var probes []ExpressionProbe
	for _, raw := range alter.GetCmds() {
		cmd := raw.GetAlterTableCmd()
		var column, constraint string
		switch {
		case cmd.GetSubtype() == pganalyze.AlterTableType_AT_ColumnDefault && cmd.GetDef() != nil:
			column = cmd.GetName()
		case cmd.GetSubtype() == pganalyze.AlterTableType_AT_AddConstraint &&
			cmd.GetDef().GetConstraint().GetContype() == pganalyze.ConstrType_CONSTR_CHECK:
			constraint = cmd.GetDef().GetConstraint().GetConname()
		default:
			continue
		}
		probe := &pganalyze.Node{Node: &pganalyze.Node_AlterTableStmt{AlterTableStmt: &pganalyze.AlterTableStmt{
			Relation: &pganalyze.RangeVar{Schemaname: schema, Relname: table, Inh: true, Relpersistence: "p"},
			Cmds:     []*pganalyze.Node{raw},
			Objtype:  alter.GetObjtype(),
		}}}
		out, err := deparseOne(probe)
		if err != nil {
			return nil, fmt.Errorf("deparse the expression probe for %q: %w", sql, err)
		}
		probes = append(probes, ExpressionProbe{Column: column, Constraint: constraint, SQL: out})
	}
	return probes, nil
}
