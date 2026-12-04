package statement

import (
	"errors"
	"fmt"

	pganalyze "github.com/pganalyze/pg_query_go/v6"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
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
// online create does not take, a foreign table's included, returns
// ErrCreatePartitionShape; its text names the clause for a reader, and a
// caller routes on the sentinel alone (errors.Is), not on the text.
func CreatedPartition(sql string) (CreatePartition, bool, error) {
	node, err := parseSingle(sql)
	if err != nil {
		return CreatePartition{}, false, err
	}
	// A foreign table can be a partition too; the online create builds a
	// plain table, so that PARTITION OF is refused rather than read as some
	// other statement.
	if node.GetCreateForeignTableStmt().GetBaseStmt().GetPartbound() != nil {
		return CreatePartition{}, false, fmt.Errorf("%w: the statement has a foreign table", ErrCreatePartitionShape)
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
	expected := AttachPartition{
		ParentSchema: parent.GetSchemaname(),
		Parent:       parent.GetRelname(),
		Schema:       create.GetRelation().GetSchemaname(),
		Name:         create.GetRelation().GetRelname(),
		Bound:        want,
	}
	if err := readBackAttach(attachSQL, expected, create.GetPartbound()); err != nil {
		return CreatePartition{}, false, fmt.Errorf("read back the attach of partition %s: %w", create.GetRelation().GetRelname(), err)
	}
	return CreatePartition{Attach: expected, AttachSQL: attachSQL}, true, nil
}

// readBackAttach parses the deparsed ATTACH again and requires it to name
// the tables expected names and to carry a bound whose parse tree is the
// CREATE's, so an expression bound is compared node for node, not only by
// its kind. It returns ErrUnexpectedPartitionBound otherwise.
func readBackAttach(attachSQL string, expected AttachPartition, bound *pganalyze.PartitionBoundSpec) error {
	got, ok, err := AttachedPartition(attachSQL)
	if err != nil {
		return err
	}
	if !ok || !sameAttachTables(got, expected) {
		return fmt.Errorf("%w: the deparsed attach names %s.%s and %s.%s, not %s.%s and %s.%s", ErrUnexpectedPartitionBound,
			got.ParentSchema, got.Parent, got.Schema, got.Name, expected.ParentSchema, expected.Parent, expected.Schema, expected.Name)
	}
	node, err := parseSingle(attachSQL)
	if err != nil {
		return err
	}
	readBound := node.GetAlterTableStmt().GetCmds()[0].GetAlterTableCmd().GetDef().GetPartitionCmd().GetBound()
	if !proto.Equal(withoutLocations(readBound), withoutLocations(bound)) {
		return fmt.Errorf("%w: the deparsed attach's bound is not the statement's", ErrUnexpectedPartitionBound)
	}
	return nil
}

// sameAttachTables reports whether two attaches name the same parent and
// table.
func sameAttachTables(a, b AttachPartition) bool {
	return a.ParentSchema == b.ParentSchema && a.Parent == b.Parent && a.Schema == b.Schema && a.Name == b.Name
}

// withoutLocations is a copy of a parse tree with every node's location
// cleared: where a node sat in the statement text is not part of what it
// says, and the deparsed text places every node elsewhere.
func withoutLocations(m proto.Message) proto.Message {
	c := proto.Clone(m)
	clearLocations(c.ProtoReflect())
	return c
}

func clearLocations(m protoreflect.Message) {
	var location protoreflect.FieldDescriptor
	m.Range(func(fd protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		switch {
		case fd.Name() == "location":
			location = fd
		case fd.IsList() && fd.Message() != nil:
			for i := range v.List().Len() {
				clearLocations(v.List().Get(i).Message())
			}
		case fd.Message() != nil && !fd.IsMap():
			clearLocations(v.Message())
		}
		return true
	})
	if location != nil {
		m.Clear(location)
	}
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
	// The grammar puts a table constraint in tableElts, above; this refuses
	// one a parser might place in constraints instead.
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
