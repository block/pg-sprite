package statement

import (
	"errors"
	"fmt"
	"slices"

	pganalyze "github.com/pganalyze/pg_query_go/v6"
)

// ErrCreatePartitionShape is returned for a CREATE TABLE ... PARTITION OF
// whose form the online create of a partition does not take: anything but
// a bare CREATE TABLE name PARTITION OF parent FOR VALUES ..., with no
// column list, constraint, IF NOT EXISTS, persistence, storage parameter,
// tablespace, access method, or partition key of its own, and a bound that
// is not DEFAULT.
var ErrCreatePartitionShape = errors.New("the online create of a partition takes only a bare CREATE TABLE name PARTITION OF parent with a FOR VALUES bound")

// CreatePartition is a lone CREATE TABLE ... PARTITION OF ... FOR VALUES:
// the partition it creates, as the attach of a table of that name to the
// parent describes it, and that ATTACH statement.
type CreatePartition struct {
	// Attach is the parent, the new table, each as the grammar spelled it
	// (an empty schema when unqualified), and the bound.
	Attach AttachPartition
	// AttachSQL is ALTER TABLE parent ATTACH PARTITION table with the
	// statement's own bound, deparsed from the parse tree of the CREATE:
	// the relation names and the bound node are the CREATE's, unchanged.
	AttachSQL string
}

// CreatedPartition returns the CREATE TABLE ... PARTITION OF a statement
// is. ok is false for every other statement. A PARTITION OF in a form the
// online create does not take returns ErrCreatePartitionShape naming the
// clause.
func CreatedPartition(sql string) (CreatePartition, bool, error) {
	node, err := parseSingle(sql)
	if err != nil {
		return CreatePartition{}, false, err
	}
	create := node.GetCreateStmt()
	if create == nil || create.GetPartbound() == nil {
		return CreatePartition{}, false, nil
	}
	if err := refuseCreatePartitionShape(create); err != nil {
		return CreatePartition{}, false, err
	}
	parent := create.GetInhRelations()[0].GetRangeVar()
	attach := &pganalyze.Node{Node: &pganalyze.Node_AlterTableStmt{AlterTableStmt: &pganalyze.AlterTableStmt{
		Relation: parent,
		Objtype:  pganalyze.ObjectType_OBJECT_TABLE,
		Cmds: []*pganalyze.Node{{Node: &pganalyze.Node_AlterTableCmd{AlterTableCmd: &pganalyze.AlterTableCmd{
			Subtype: pganalyze.AlterTableType_AT_AttachPartition,
			Def: &pganalyze.Node{Node: &pganalyze.Node_PartitionCmd{PartitionCmd: &pganalyze.PartitionCmd{
				Name:  create.GetRelation(),
				Bound: create.GetPartbound(),
			}}},
			Behavior: pganalyze.DropBehavior_DROP_RESTRICT,
		}}}},
	}}}
	attachSQL, err := deparseOne(attach)
	if err != nil {
		return CreatePartition{}, false, fmt.Errorf("deparse the attach of partition %s: %w", create.GetRelation().GetRelname(), err)
	}
	want, err := partitionBound(create.GetPartbound())
	if err != nil {
		return CreatePartition{}, false, err
	}
	// The deparsed ATTACH is read back and must name the same tables and
	// bound as the CREATE, or it is not the statement the CREATE described.
	got, ok, err := AttachedPartition(attachSQL)
	if err != nil {
		return CreatePartition{}, false, fmt.Errorf("read back the attach of partition %s: %w", create.GetRelation().GetRelname(), err)
	}
	expected := AttachPartition{
		ParentSchema: parent.GetSchemaname(),
		Parent:       parent.GetRelname(),
		Schema:       create.GetRelation().GetSchemaname(),
		Name:         create.GetRelation().GetRelname(),
		Bound:        want,
	}
	if !ok || !sameAttach(got, expected) {
		return CreatePartition{}, false, fmt.Errorf("%w: the attach deparsed from %q reads back as %+v, not %+v",
			ErrUnexpectedPartitionBound, sql, got, expected)
	}
	return CreatePartition{Attach: expected, AttachSQL: attachSQL}, true, nil
}

// refuseCreatePartitionShape returns ErrCreatePartitionShape for a clause of
// create the online create of a partition does not carry to the standalone
// table it builds.
func refuseCreatePartitionShape(create *pganalyze.CreateStmt) error {
	refuse := func(clause string) error {
		return fmt.Errorf("%w: the statement has %s", ErrCreatePartitionShape, clause)
	}
	switch {
	case len(create.GetInhRelations()) != 1 || create.GetInhRelations()[0].GetRangeVar() == nil:
		return refuse("no single partitioned parent")
	case create.GetPartbound().GetIsDefault():
		return refuse("a DEFAULT bound")
	case len(create.GetTableElts()) > 0:
		return refuse("a column list or table constraint")
	case len(create.GetConstraints()) > 0:
		return refuse("a table constraint")
	case create.GetIfNotExists():
		return refuse("IF NOT EXISTS")
	case create.GetRelation().GetRelpersistence() != "p":
		return refuse("TEMPORARY or UNLOGGED")
	case create.GetPartspec() != nil:
		return refuse("a PARTITION BY of its own")
	case len(create.GetOptions()) > 0:
		return refuse("storage parameters (WITH ...)")
	case create.GetTablespacename() != "":
		return refuse("a TABLESPACE")
	case create.GetAccessMethod() != "":
		return refuse("an access method (USING ...)")
	case create.GetOncommit() != pganalyze.OnCommitAction_ONCOMMIT_NOOP:
		return refuse("ON COMMIT")
	}
	return nil
}

// sameAttach reports whether two attaches name the same tables and bound.
func sameAttach(a, b AttachPartition) bool {
	return a.ParentSchema == b.ParentSchema && a.Parent == b.Parent &&
		a.Schema == b.Schema && a.Name == b.Name && sameBound(a.Bound, b.Bound)
}

// sameBound reports whether two bounds have the same form and values.
func sameBound(a, b PartitionBound) bool {
	return a.Default == b.Default && a.Strategy == b.Strategy &&
		a.Modulus == b.Modulus && a.Remainder == b.Remainder &&
		slices.Equal(a.List, b.List) && slices.Equal(a.Lower, b.Lower) && slices.Equal(a.Upper, b.Upper)
}
