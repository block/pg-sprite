package statement

import (
	"errors"
	"fmt"
	"slices"

	pganalyze "github.com/pganalyze/pg_query_go/v6"
)

// Typed refusals for a desired partitions file. The caller branches with
// errors.Is, never on text. Each is returned inside a [*PartitionsFileError]
// that names the refused statement.
var (
	// ErrPartitionsFileStatement is returned for a statement in a desired
	// partitions file other than a CREATE TABLE ... PARTITION OF: the file
	// declares the partitions of one table, and the table itself, its
	// indexes, and any other object belong in files of their own.
	ErrPartitionsFileStatement = errors.New("a desired partitions file holds only CREATE TABLE ... PARTITION OF statements")
	// ErrPartitionsParent is returned for a partition of a second parent:
	// a desired partitions file declares the partitions of one table.
	ErrPartitionsParent = errors.New("a desired partitions file declares the partitions of one parent table")
	// ErrPartitionListedTwice is returned for a partition name the file
	// declares a second time.
	ErrPartitionListedTwice = errors.New("a desired partitions file declares each partition once")
	// ErrDesiredDefaultPartition is returned for a PARTITION OF ... DEFAULT:
	// attaching a DEFAULT partition, and creating any partition beside one,
	// opens a write window on the DEFAULT partition that a desired-state
	// plan does not accept.
	ErrDesiredDefaultPartition = errors.New("a desired partitions file does not declare a DEFAULT partition")
	// ErrDesiredSubpartition is returned for a partition that declares a
	// PARTITION BY of its own: the online create of a partition builds a
	// plain table.
	ErrDesiredSubpartition = errors.New("a desired partitions file does not declare a partition that is itself partitioned")
)

// PartitionsFileError is one refused statement of a desired partitions file:
// the statement and why it is refused. It matches the cause's sentinel, one
// of the partitions file refusals above or [ErrCreatePartitionShape] for a
// clause the online create of a partition does not take.
type PartitionsFileError struct {
	// SQL is the refused statement in the deparser's canonical form.
	SQL string
	// Err is why the statement is refused.
	Err error
}

func (e *PartitionsFileError) Error() string {
	return fmt.Sprintf("%v: %s", e.Err, e.SQL)
}

// Unwrap returns the cause.
func (e *PartitionsFileError) Unwrap() error { return e.Err }

// DesiredPartitions proves a desired-state schema file declares partitions
// of one table: every statement is an unqualified, bare CREATE TABLE name
// PARTITION OF parent FOR VALUES ..., each name declared once, all of one
// parent, none DEFAULT and none partitioned itself. Only [ParseDesiredFile]
// produces a non-zero value.
//
// The names are schema-relative, as a desired table file's are: a plan
// resolves the parent and each partition in the schema the caller names.
// A plan converges a live parent onto the file by creating each declared
// partition the parent lacks; it never drops, detaches, or re-bounds a live
// partition.
type DesiredPartitions struct {
	parent     string
	partitions []DesiredPartition
}

// DesiredPartition is one partition a desired partitions file declares.
type DesiredPartition struct {
	// Name is the partition's unqualified name.
	Name string
	// Statement is its CREATE TABLE ... PARTITION OF in the deparser's
	// canonical form, unqualified as the file wrote it.
	Statement Statement
}

// Parent returns the unqualified name of the partitioned table the file
// declares partitions of.
func (d DesiredPartitions) Parent() string { return d.parent }

// Partitions returns the declared partitions in file order. The slice is a
// copy.
func (d DesiredPartitions) Partitions() []DesiredPartition { return slices.Clone(d.partitions) }

// Statements returns each declared partition's CREATE TABLE ... PARTITION
// OF in file order. The slice is a copy.
func (d DesiredPartitions) Statements() []Statement {
	out := make([]Statement, len(d.partitions))
	for i, p := range d.partitions {
		out[i] = p.Statement
	}
	return out
}

// declaresPartitions reports whether a parsed file selects the partitions
// front door: some statement is a CREATE TABLE ... PARTITION OF and no
// CREATE TABLE is anything else. A file that also declares the parent stays
// a table file, so its refusal says the partitions belong in a file of
// their own.
func declaresPartitions(tree *pganalyze.ParseResult) bool {
	partition := false
	for _, raw := range tree.GetStmts() {
		create := raw.GetStmt().GetCreateStmt()
		if create == nil {
			continue
		}
		if !isPartition(create) {
			return false
		}
		partition = true
	}
	return partition
}

// parseDesiredPartitionsTree admits tree, the parse of a source file that
// declares partitions, collecting every refused statement.
func parseDesiredPartitionsTree(source *desiredSource, tree *pganalyze.ParseResult) (DesiredPartitions, error) {
	var desired DesiredPartitions
	refused := newRefusalCollector(source)
	seen := map[string]bool{}
	for i, raw := range tree.GetStmts() {
		partition, err := admitDesiredPartition(raw.GetStmt(), desired.parent)
		if err == nil && seen[partition.Name] {
			err = &PartitionsFileError{SQL: partition.Statement.SQL(), Err: ErrPartitionListedTwice}
		}
		if err != nil {
			if err := refused.refuse(i, raw, err); err != nil {
				return DesiredPartitions{}, err
			}
			continue
		}
		seen[partition.Name] = true
		if desired.parent == "" {
			desired.parent = parentName(raw.GetStmt().GetCreateStmt())
		}
		desired.partitions = append(desired.partitions, partition)
	}
	if err := refused.err(); err != nil {
		return DesiredPartitions{}, err
	}
	return desired, nil
}

// admitDesiredPartition admits node, one statement of a partitions file
// whose parent so far is parent (empty before the first partition).
func admitDesiredPartition(node *pganalyze.Node, parent string) (DesiredPartition, error) {
	sql, err := deparseOne(node)
	if err != nil {
		return DesiredPartition{}, err
	}
	create := node.GetCreateStmt()
	if create == nil || !isPartition(create) {
		return DesiredPartition{}, &PartitionsFileError{SQL: sql, Err: ErrPartitionsFileStatement}
	}
	rel := create.GetRelation()
	if rel.GetSchemaname() != "" {
		return DesiredPartition{}, fmt.Errorf("%w: %s.%s", ErrQualifiedName, rel.GetSchemaname(), rel.GetRelname())
	}
	for _, inh := range create.GetInhRelations() {
		if r := inh.GetRangeVar(); r.GetSchemaname() != "" {
			return DesiredPartition{}, fmt.Errorf("%w: %s.%s", ErrQualifiedName, r.GetSchemaname(), r.GetRelname())
		}
	}
	switch {
	case create.GetPartbound().GetIsDefault():
		return DesiredPartition{}, &PartitionsFileError{SQL: sql, Err: ErrDesiredDefaultPartition}
	case isPartitioned(create):
		return DesiredPartition{}, &PartitionsFileError{SQL: sql, Err: ErrDesiredSubpartition}
	}
	if _, _, err := CreatedPartition(sql); err != nil {
		if errors.Is(err, ErrCreatePartitionShape) {
			return DesiredPartition{}, &PartitionsFileError{SQL: sql, Err: err}
		}
		return DesiredPartition{}, err
	}
	if parent != "" && parentName(create) != parent {
		return DesiredPartition{}, &PartitionsFileError{SQL: sql, Err: ErrPartitionsParent}
	}
	st, err := ParseOne(sql)
	if err != nil {
		return DesiredPartition{}, fmt.Errorf("classify %s: %w", sql, err)
	}
	return DesiredPartition{Name: rel.GetRelname(), Statement: st}, nil
}

// parentName returns the parent a CREATE TABLE ... PARTITION OF names. The
// caller has admitted the statement, so it names exactly one.
func parentName(create *pganalyze.CreateStmt) string {
	return create.GetInhRelations()[0].GetRangeVar().GetRelname()
}
