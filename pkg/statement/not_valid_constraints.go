package statement

import (
	"fmt"

	pganalyze "github.com/pganalyze/pg_query_go/v6"
)

// DeferNotValidConstraints returns the statements that build a CREATE TABLE
// the way its NOT VALID constraints declare it. CREATE TABLE accepts NOT
// VALID on a table CHECK or FOREIGN KEY constraint and ignores it, so the
// server validates every constraint it creates. The result is the CREATE
// TABLE without those constraints, followed by one ALTER TABLE ... ADD
// CONSTRAINT ... NOT VALID for each, in the order the statement declares
// them, which leaves each one unvalidated. The ALTER TABLE names the table
// the way the CREATE TABLE does, so it runs under the same search_path.
//
// Any other statement, and a CREATE TABLE with no NOT VALID constraint,
// comes back as the one statement it is.
func DeferNotValidConstraints(sql string) ([]string, error) {
	node, err := parseSingle(sql)
	if err != nil {
		return nil, err
	}
	create := node.GetCreateStmt()
	if create == nil {
		return []string{sql}, nil
	}
	var kept []*pganalyze.Node
	var deferred []*pganalyze.Constraint
	for _, elt := range create.GetTableElts() {
		if con := elt.GetConstraint(); con != nil && con.GetSkipValidation() {
			deferred = append(deferred, con)
			continue
		}
		kept = append(kept, elt)
	}
	if len(deferred) == 0 {
		return []string{sql}, nil
	}
	create.TableElts = kept
	table, err := deparseOne(node)
	if err != nil {
		return nil, fmt.Errorf("deparse table %s without its NOT VALID constraints: %w", create.GetRelation().GetRelname(), err)
	}
	out := []string{table}
	for _, con := range deferred {
		con.InitiallyValid = false
		alter := &pganalyze.Node{Node: &pganalyze.Node_AlterTableStmt{AlterTableStmt: &pganalyze.AlterTableStmt{
			Relation: create.GetRelation(),
			Objtype:  pganalyze.ObjectType_OBJECT_TABLE,
			Cmds: []*pganalyze.Node{{Node: &pganalyze.Node_AlterTableCmd{AlterTableCmd: &pganalyze.AlterTableCmd{
				Subtype:  pganalyze.AlterTableType_AT_AddConstraint,
				Def:      &pganalyze.Node{Node: &pganalyze.Node_Constraint{Constraint: con}},
				Behavior: pganalyze.DropBehavior_DROP_RESTRICT,
			}}}},
		}}}
		add, err := deparseOne(alter)
		if err != nil {
			return nil, fmt.Errorf("deparse NOT VALID constraint %q of table %s: %w", con.GetConname(), create.GetRelation().GetRelname(), err)
		}
		out = append(out, add)
	}
	return out, nil
}
