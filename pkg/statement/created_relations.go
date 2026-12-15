package statement

import (
	"errors"
	"fmt"

	pganalyze "github.com/pganalyze/pg_query_go/v6"
	pgquery "github.com/wasilibs/go-pgquery"
)

// CreatedRelationNames returns the relation names one statement occupies in
// the schema of the table it targets, the same claims the create path takes
// for a desired set: a CREATE TABLE claims the table name plus its
// ImplicitRelationNames, a CREATE INDEX its explicit name, and an ALTER
// TABLE the first-choice names of the constraint indexes and column-owned
// sequences it adds. The two differ: a CREATE TABLE's names are numbered
// and collapsed the way the server chooses them within the statement, so
// two of its generated names never coincide, while an ALTER TABLE's are
// each the server's first choice, so two of its constraints whose
// generated names coincide claim one name twice, which a claim map
// refuses. An ALTER TABLE ... ADD CONSTRAINT ... USING INDEX claims the
// constraint's name only when it renames the index to it, and a RENAME TO
// of an index, table, or sequence claims the new name. A rename of a
// constraint is refused with ErrConstraintRenameRelation. A name the server
// invents outright (an unnamed CREATE INDEX) and a statement that adds no
// relation claim nothing. Plans for several tables in one schema run
// as separate statements against one pg_class namespace, so a name two of
// their statements claim is a collision none of their plans can see alone.
func CreatedRelationNames(sql string) ([]string, error) {
	tree, err := pgquery.Parse(sql)
	if err != nil {
		return nil, fmt.Errorf("parse statement: %w", err)
	}
	if n := len(tree.GetStmts()); n != 1 {
		return nil, fmt.Errorf("%w: got %d", ErrNotOneStatement, n)
	}
	node := tree.GetStmts()[0].GetStmt()
	switch {
	case node.GetCreateStmt() != nil:
		implicit, err := ImplicitRelationNames(sql)
		if err != nil {
			return nil, err
		}
		return append([]string{node.GetCreateStmt().GetRelation().GetRelname()}, implicit...), nil
	case node.GetIndexStmt() != nil:
		if name := node.GetIndexStmt().GetIdxname(); name != "" {
			return []string{name}, nil
		}
		return nil, nil
	case node.GetAlterTableStmt() != nil:
		return alterTableRelationNames(node.GetAlterTableStmt()), nil
	case node.GetRenameStmt() != nil:
		return renameRelationNames(node.GetRenameStmt())
	default:
		return nil, nil
	}
}

// alterTableRelationNames returns the first-choice relation names an ALTER
// TABLE's commands add in the table's schema: the sequence of an added
// serial or identity column, the index of an added PRIMARY KEY, UNIQUE, or
// EXCLUDE constraint (inline on an added column or table-level), the name an
// ADD CONSTRAINT ... USING INDEX renames its index to, and the sequence of
// an identity added to an existing column.
func alterTableRelationNames(alter *pganalyze.AlterTableStmt) []string {
	if alter.GetObjtype() != pganalyze.ObjectType_OBJECT_TABLE {
		return nil
	}
	schema := alter.GetRelation().GetSchemaname()
	table := alter.GetRelation().GetRelname()
	var names []string
	for _, node := range alter.GetCmds() {
		cmd := node.GetAlterTableCmd()
		switch cmd.GetSubtype() {
		case pganalyze.AlterTableType_AT_AddColumn:
			col := cmd.GetDef().GetColumnDef()
			if name, ok := columnSequenceName(schema, table, col); ok {
				names = append(names, name)
			}
			for i, c := range col.GetConstraints() {
				if choice, ok := inlineConstraintIndexChoice(col.GetColname(), c.GetConstraint(), inlineDeferral(col.GetConstraints(), i)); ok {
					names = append(names, choice.firstChoice(table))
				}
			}
		case pganalyze.AlterTableType_AT_AddConstraint:
			con := cmd.GetDef().GetConstraint()
			if index := con.GetIndexname(); index != "" {
				if name := con.GetConname(); name != "" && name != index {
					names = append(names, name)
				}
				continue
			}
			if choice, ok := constraintIndexChoice(con); ok {
				names = append(names, choice.firstChoice(table))
			}
		case pganalyze.AlterTableType_AT_AddIdentity:
			col := &pganalyze.ColumnDef{Colname: cmd.GetName(), Constraints: []*pganalyze.Node{cmd.GetDef()}}
			if name, ok := columnSequenceName(schema, table, col); ok {
				names = append(names, name)
			}
		}
	}
	return names
}

// ErrConstraintRenameRelation is returned by CreatedRelationNames for an
// ALTER TABLE ... RENAME CONSTRAINT. A PRIMARY KEY, UNIQUE, or EXCLUDE
// constraint renames its index with it, and a CHECK or foreign key has no
// index, so whether the statement takes a relation name depends on a
// constraint the statement does not show.
var ErrConstraintRenameRelation = errors.New("a constraint rename takes a relation name only when the constraint has an index, which the statement does not show")

// renameRelationNames returns the name a RENAME statement gives a relation
// in its schema: the new name of a renamed index, table, or sequence. A
// renamed column, and a rename of any object that is not a relation, claim
// nothing.
func renameRelationNames(rename *pganalyze.RenameStmt) ([]string, error) {
	switch rename.GetRenameType() {
	case pganalyze.ObjectType_OBJECT_INDEX, pganalyze.ObjectType_OBJECT_TABLE, pganalyze.ObjectType_OBJECT_SEQUENCE:
		return []string{rename.GetNewname()}, nil
	case pganalyze.ObjectType_OBJECT_TABCONSTRAINT:
		return nil, fmt.Errorf("%w: %s", ErrConstraintRenameRelation, rename.GetSubname())
	default:
		return nil, nil
	}
}
