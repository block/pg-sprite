package executor

import (
	"context"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/statement"
)

// A unique index on a partitioned table can only enforce uniqueness inside
// each partition, so PostgreSQL requires its plain key columns to contain the
// partition key of every partitioned table it is created on, each under the
// key's collation and with the equality operator of the key's operator class,
// and refuses a partition key that is an expression outright. It checks one
// partitioned table at a time, as each gets its index: on the parent a
// mismatch is refused at the ON ONLY step, which creates nothing, but on a
// sub-partitioned partition only at that partition's step, after the parent's
// invalid index exists, and a rerun resumes into that index and fails at the
// same step. So the build checks the parent and every sub-partitioned
// partition first and refuses with nothing created.
//
// The check matches columns by name, as the partitions of a tree name their
// columns alike. An element's collation is the one it names, else its
// column's; its equality operator is that of the operator class it names,
// else of its column type's default btree class, which for a type with no
// default class of its own, such as varchar, is the one its implicit
// binary-coercible cast reaches. A name or default the check cannot resolve
// as the server does is not judged, which leaves that element to the
// server's own check, as an element of a type the server serves through a
// polymorphic default class (an array, an enum, a range, a composite) is.

// UniqueIndexPartitionKeyError reports a unique index whose plain key columns
// do not contain the partition key of every partitioned table in the tree. It
// unwraps to ErrUniqueIndexPartitionKey.
type UniqueIndexPartitionKeyError struct {
	// Schema and Index name the requested index.
	Schema string
	Index  string
	// Missing lists, parents before their partitions, each partitioned table
	// whose partition key the index does not contain.
	Missing []MissingPartitionKey
}

// MissingPartitionKey is one partitioned table whose partition key a unique
// index does not contain.
type MissingPartitionKey struct {
	// Schema and Table name the partitioned table.
	Schema string
	Table  string
	// Columns are its partition key columns the index's key lacks, in key
	// order.
	Columns []string
	// Mismatched are its partition key columns the index's key names only
	// under another collation or equality operator than the key's, in key
	// order.
	Mismatched []MismatchedPartitionKeyColumn
	// Expression is true when its partition key includes an expression,
	// which no unique index can contain.
	Expression bool
}

// PartitionKeyMismatch is why the index's elements for a partition key column
// do not match it.
type PartitionKeyMismatch string

const (
	// PartitionKeyMismatchCollation is when no element for the column uses
	// the partition key's collation.
	PartitionKeyMismatchCollation PartitionKeyMismatch = "collation"
	// PartitionKeyMismatchEquality is when the elements for the column that
	// use the partition key's collation compare with another equality
	// operator than the key's operator class.
	PartitionKeyMismatchEquality PartitionKeyMismatch = "equality-operator"
)

// MismatchedPartitionKeyColumn is one partition key column a unique index
// names only under another collation or equality operator than the key's.
type MismatchedPartitionKeyColumn struct {
	Column   string
	Mismatch PartitionKeyMismatch
	// Want names, schema-qualified, the partition key's collation for a
	// collation mismatch, or its operator class for an equality mismatch.
	// It is display text, not quoted for SQL: quote each part before
	// writing it into a statement, as a collation such as "C" needs.
	Want string
}

// Error implements the error interface.
func (e *UniqueIndexPartitionKeyError) Error() string {
	parts := make([]string, 0, len(e.Missing))
	for _, m := range e.Missing {
		table := qualifiedName(m.Schema, m.Table)
		if len(m.Columns) > 0 {
			parts = append(parts, fmt.Sprintf("it lacks partition key column(s) %s of %s", strings.Join(m.Columns, ", "), table))
		}
		for _, c := range m.Mismatched {
			switch c.Mismatch {
			case PartitionKeyMismatchCollation:
				parts = append(parts, fmt.Sprintf("it names partition key column %s of %s only under another collation than the key's %s", c.Column, table, c.Want))
			case PartitionKeyMismatchEquality:
				parts = append(parts, fmt.Sprintf("it names partition key column %s of %s only with another equality operator than the key's operator class %s", c.Column, table, c.Want))
			default:
				parts = append(parts, fmt.Sprintf("it names partition key column %s of %s only in a form that does not match the key (%s)", c.Column, table, c.Mismatch))
			}
		}
		if m.Expression {
			parts = append(parts, fmt.Sprintf("%s is partitioned by an expression, which no unique index can contain", table))
		}
	}
	return fmt.Sprintf("%v: unique index %s cannot be created: %s",
		ErrUniqueIndexPartitionKey, qualifiedName(e.Schema, e.Index), strings.Join(parts, "; "))
}

// Unwrap returns ErrUniqueIndexPartitionKey.
func (e *UniqueIndexPartitionKeyError) Unwrap() error { return ErrUniqueIndexPartitionKey }

// keyedTable is a partitioned table of the tree whose partition key a unique
// index must contain.
type keyedTable struct {
	oid    uint32
	schema string
	name   string
}

// keyedTables lists the target and every sub-partitioned partition of tree,
// parents before their partitions, as listPartitionTree orders the tree.
func keyedTables(target indexTarget, tree []partitionNode) []keyedTable {
	tables := []keyedTable{{oid: target.tableOID, schema: target.schema, name: target.table}}
	for _, n := range tree {
		if n.subPartitioned() {
			tables = append(tables, keyedTable{oid: n.oid, schema: n.schema, name: n.name})
		}
	}
	return tables
}

// keyElement is one plain column of a unique index's key with the collation
// and operator class it names, resolved.
type keyElement struct {
	column string
	// namesCollation is whether the element names a collation; collation
	// is the one it resolves to, zero when it resolves to none.
	namesCollation bool
	collation      uint32
	// namesOpclass is whether the element names an operator class;
	// equality is that class's equality operator, zero when the name
	// resolves to none.
	namesOpclass bool
	equality     uint32
}

// plainKeyElements is the key of a constraint over columns, which names no
// collation and no operator class.
func plainKeyElements(columns []string) []statement.IndexKeyElement {
	elems := make([]statement.IndexKeyElement, 0, len(columns))
	for _, c := range columns {
		elems = append(elems, statement.IndexKeyElement{Column: c})
	}
	return elems
}

// readUncoveredPartitionKeys reads the partition keys of tables and returns
// the *UniqueIndexPartitionKeyError for the index whose plain key elements
// are elems, or nil when it contains every one. schema is the index's and
// its table's, the first schema of the search_path the build creates the
// parent's index under, which an unqualified name an element spells resolves
// in after the catalog.
func readUncoveredPartitionKeys(ctx context.Context, q querier, schema, index string, elems []statement.IndexKeyElement, tables []keyedTable) error {
	oids := make([]uint32, 0, len(tables))
	for _, t := range tables {
		oids = append(oids, t.oid)
	}
	keys, err := partitionKeys(ctx, q, oids)
	if err != nil {
		return err
	}
	resolved := make([]keyElement, 0, len(elems))
	for _, e := range elems {
		r := keyElement{column: e.Column, namesCollation: len(e.Collation) > 0, namesOpclass: len(e.Opclass) > 0}
		if r.namesCollation {
			if r.collation, err = resolveElementName(ctx, q, elementCollationSQL, schema, e.Collation); err != nil {
				return fmt.Errorf("read the collation of key column %s of index %s: %w", e.Column, qualifiedName(schema, index), err)
			}
		}
		if r.namesOpclass {
			if r.equality, err = resolveElementName(ctx, q, elementOpclassEqualitySQL, schema, e.Opclass); err != nil {
				return fmt.Errorf("read the operator class of key column %s of index %s: %w", e.Column, qualifiedName(schema, index), err)
			}
		}
		resolved = append(resolved, r)
	}
	return checkUniquePartitionKeys(schema, index, resolved, tables, keys)
}

// checkUniquePartitionKeys compares the index's plain key elements with each
// table's partition key, keyed by table OID. Columns match by exact name; a
// matched column must also match the key's collation and equality operator
// in at least one of the elements that name it.
func checkUniquePartitionKeys(schema, index string, elems []keyElement, tables []keyedTable, keys map[uint32][]partitionKeyColumn) error {
	var missing []MissingPartitionKey
	for _, t := range tables {
		m := MissingPartitionKey{Schema: t.schema, Table: t.name}
		for _, k := range keys[t.oid] {
			if k.name == "" {
				m.Expression = true
				continue
			}
			named, collationMatched, matched := matchKeyColumn(k, elems)
			switch {
			case matched:
			case !named:
				m.Columns = append(m.Columns, k.name)
			case !collationMatched:
				m.Mismatched = append(m.Mismatched, MismatchedPartitionKeyColumn{Column: k.name, Mismatch: PartitionKeyMismatchCollation, Want: k.collationName})
			default:
				m.Mismatched = append(m.Mismatched, MismatchedPartitionKeyColumn{Column: k.name, Mismatch: PartitionKeyMismatchEquality, Want: k.opclassName})
			}
		}
		if len(m.Columns) > 0 || len(m.Mismatched) > 0 || m.Expression {
			missing = append(missing, m)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	return &UniqueIndexPartitionKeyError{Schema: schema, Index: index, Missing: missing}
}

// matchKeyColumn reports whether any element names the partition key column
// k, whether any of those uses its collation, and whether any of those also
// compares with its equality operator, the match the server requires.
func matchKeyColumn(k partitionKeyColumn, elems []keyElement) (named, collationMatched, matched bool) {
	for _, e := range elems {
		if e.column != k.name {
			continue
		}
		named = true
		if !collationMatches(k, e) {
			continue
		}
		collationMatched = true
		if equalityMatches(k, e) {
			matched = true
		}
	}
	return named, collationMatched, matched
}

// collationMatches is whether element e uses partition key column k's
// collation. A key without a collation is not judged: an element that names
// one for such a column is refused by the server at the parent's own step,
// and so is a collation name that resolves to none.
func collationMatches(k partitionKeyColumn, e keyElement) bool {
	if k.collation == 0 {
		return true
	}
	if !e.namesCollation {
		return k.columnCollation == k.collation
	}
	if e.collation == 0 {
		return true
	}
	return e.collation == k.collation
}

// equalityMatches is whether element e compares with partition key column
// k's equality operator. An operator the check could not resolve, on either
// side, is not judged.
func equalityMatches(k partitionKeyColumn, e keyElement) bool {
	equality := k.defaultEquality
	if e.namesOpclass {
		equality = e.equality
	}
	if equality == 0 || k.equality == 0 {
		return true
	}
	return equality == k.equality
}

// AdmitPartitionedUniqueIndex is the catalog half of the partitioned index
// build's admission, for a statement AdmitPartitionedIndexShape admitted: a
// unique index whose plain key columns do not contain the partition key of
// the target and of every sub-partitioned partition, each under the key's
// collation and equality operator, is refused with the build's own
// *UniqueIndexPartitionKeyError, which the build returns under its table lock
// before it creates anything. A dry run calls it to learn that refusal
// without running the build. It only reads the catalog, in bounded
// transactions on the pool that always roll back; the pool must come from
// pkg/dbconn. A non-unique index is admitted without a read.
func AdmitPartitionedUniqueIndex(ctx context.Context, pool *pgxpool.Pool, sql string) error {
	st, op, err := admitPartitionedIndexShape(sql)
	if err != nil {
		return err
	}
	if !op.Unique {
		return nil
	}
	keyElements, err := statement.IndexKeyElements(sql)
	if err != nil {
		return fmt.Errorf("read the key columns of index %s: %w", qualifiedName(st.Schema(), op.Name), err)
	}
	return briefTx{pool: pool}.read(ctx, "read the partition keys", func(ctx context.Context, q querier) error {
		target, err := resolveTarget(ctx, q, concurrentIndexBuild{index: op.Name, tableSchema: st.Schema(), table: st.Table()})
		if err != nil {
			return err
		}
		tree, err := listPartitionTree(ctx, q, target.tableOID)
		if err != nil {
			return err
		}
		return readUncoveredPartitionKeys(ctx, q, target.schema, op.Name, keyElements, keyedTables(target, tree))
	})
}
