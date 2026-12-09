package executor

import (
	"context"
	"fmt"
)

// The catalog reads the partitioned foreign key's parent step makes of every
// partition at once, under the tree's SHARE ROW EXCLUSIVE, and for the
// read-back the referenced table's ACCESS EXCLUSIVE too: the same facts
// fkColumnAttnums, readForeignKeys, and adoptedFKs read of one table, in a
// fixed number of statements whatever the number of partitions, so the
// number of statements, and of round trips, under the locks does not grow
// with the tree. Every read runs under
// catalogReadPath, and every relation, function, operator, and cast is
// pg_catalog-qualified (CO-9).

// fkColumnsRead is one table's foreign key columns as one read found them:
// the attribute number of every column in the foreign key's order, or the
// first column, in that order, the table does not have.
type fkColumnsRead struct {
	attnums []int16
	// lacksColumn is whether the table does not have the column missing
	// names; any name, the empty one included, can be missing.
	lacksColumn bool
	missing     string
}

// of returns the attribute numbers, or the error fkColumnAttnums returns
// for a table without one of the columns. A table the read did not cover
// has neither, and fails closed.
func (r fkColumnsRead) of(node partitionNode) ([]int16, error) {
	if r.lacksColumn {
		return nil, fmt.Errorf("table %s has no column %q for the foreign key", node.qualified(), r.missing)
	}
	if len(r.attnums) == 0 {
		return nil, fmt.Errorf("%w: the foreign key columns of %s were not read", ErrInvariantViolation, node.qualified())
	}
	return r.attnums, nil
}

// fkColumnsOfSQL is fkColumnSQL for every table in $1 and every column in
// $2: one row per table and column, in the foreign key's order, with a NULL
// attnum when the table has no live column of that name.
const fkColumnsOfSQL = `SELECT r.relid, w.name, a.attnum
		   FROM pg_catalog.unnest($1::pg_catalog.oid[]) AS r(relid)
		  CROSS JOIN pg_catalog.unnest($2::pg_catalog.name[]) WITH ORDINALITY AS w(name, ord)
		   LEFT JOIN pg_catalog.pg_attribute a
		          ON a.attrelid OPERATOR(pg_catalog.=) r.relid
		         AND a.attname OPERATOR(pg_catalog.=) w.name
		         AND a.attnum OPERATOR(pg_catalog.>) 0
		         AND NOT a.attisdropped
		  ORDER BY r.relid, w.ord`

// readFKColumnsOf reads the attribute numbers of the foreign key's columns
// of every node in one statement, keyed by the node's OID, and nothing else
// of them. A name too long to be a column's is read as missing from every
// table that has all the names before it (askableColumnNames), so the
// table is refused by name.
func readFKColumnsOf(ctx context.Context, q querier, nodes []partitionNode, names []string) (map[uint32]fkColumnsRead, error) {
	oids := make([]uint32, 0, len(nodes))
	for _, n := range nodes {
		oids = append(oids, n.oid)
	}
	asked, tooLong := askableColumnNames(names)
	rows, err := q.Query(ctx, fkColumnsOfSQL, oids, asked)
	if err != nil {
		return nil, fmt.Errorf("read the foreign key columns of %d tables: %w", len(nodes), err)
	}
	defer rows.Close()
	found := make(map[uint32]fkColumnsRead, len(nodes))
	for rows.Next() {
		var (
			relid  uint32
			name   string
			attnum *int16
		)
		if err := rows.Scan(&relid, &name, &attnum); err != nil {
			return nil, fmt.Errorf("scan the foreign key columns of %d tables: %w", len(nodes), err)
		}
		read := found[relid]
		switch {
		case read.lacksColumn:
			// A column earlier in the foreign key's order is already missing.
		case attnum == nil:
			read.lacksColumn, read.missing = true, name
		default:
			read.attnums = append(read.attnums, *attnum)
		}
		found[relid] = read
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read the foreign key columns of %d tables: %w", len(nodes), err)
	}
	if tooLong != nil {
		for _, n := range nodes {
			read := found[n.oid]
			if !read.lacksColumn {
				read.lacksColumn, read.missing = true, *tooLong
			}
			found[n.oid] = read
		}
	}
	return found, nil
}

// foreignKeysOfSQLFormat is foreignKeysSQLFormat for every table in $1, each
// row led by the table's OID.
const foreignKeysOfSQLFormat = `SELECT k.conrelid, ` + foreignKeyColumnsFormat + `
		   FROM pg_catalog.pg_constraint k
		  WHERE k.conrelid OPERATOR(pg_catalog.=) ANY ($1::pg_catalog.oid[])
		    AND k.contype::pg_catalog.text OPERATOR(pg_catalog.=) 'f'
		  ORDER BY k.conrelid, k.oid`

// readForeignKeysOf lists the foreign keys of every node in one statement,
// keyed by the node's OID, each node's in OID order as readForeignKeys lists
// them. A node without a foreign key has no entry.
func readForeignKeysOf(ctx context.Context, q querier, nodes []partitionNode, serverMajor int) (map[uint32][]catalogFK, error) {
	oids := make([]uint32, 0, len(nodes))
	for _, n := range nodes {
		oids = append(oids, n.oid)
	}
	deleteSetColumns, notEnforced := foreignKeyVersionColumns(serverMajor)
	rows, err := q.Query(ctx, fmt.Sprintf(foreignKeysOfSQLFormat, deleteSetColumns, notEnforced), oids)
	if err != nil {
		return nil, fmt.Errorf("list the foreign keys of %d partitions: %w", len(nodes), err)
	}
	defer rows.Close()
	found := make(map[uint32][]catalogFK, len(nodes))
	for rows.Next() {
		var (
			relid uint32
			k     catalogFK
		)
		if err := rows.Scan(append([]any{&relid}, foreignKeyScanTargets(&k)...)...); err != nil {
			return nil, fmt.Errorf("scan the foreign keys of %d partitions: %w", len(nodes), err)
		}
		found[relid] = append(found[relid], k)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list the foreign keys of %d partitions: %w", len(nodes), err)
	}
	return found, nil
}

// adoptedLeafFKsSQL is adoptedFKsSQL for every partition in $1: one row for
// every constraint of the partition the parent's constraint $2 adopted, and
// one row with NULLs for a partition where it adopted none.
const adoptedLeafFKsSQL = `SELECT r.leaf, k.oid, k.convalidated
		   FROM pg_catalog.unnest($1::pg_catalog.oid[]) WITH ORDINALITY AS r(leaf, ord)
		   LEFT JOIN pg_catalog.pg_constraint k
		          ON k.conrelid OPERATOR(pg_catalog.=) r.leaf
		         AND k.conparentid OPERATOR(pg_catalog.=) $2
		  ORDER BY r.ord, k.oid`

// readAdoptedLeafFKs lists, in one statement, the constraints the parent's
// constraint parentOID adopted on every partition of the tree, keyed by the
// partition's OID, each partition's in OID order as adoptedFKs lists them. A
// partition where it adopted none has no entry.
func readAdoptedLeafFKs(ctx context.Context, q querier, tree []partitionNode, parentOID uint32) (map[uint32][]adoptedFK, error) {
	oids := make([]uint32, 0, len(tree))
	for _, n := range tree {
		oids = append(oids, n.oid)
	}
	rows, err := q.Query(ctx, adoptedLeafFKsSQL, oids, parentOID)
	if err != nil {
		return nil, fmt.Errorf("list the partitions' foreign keys adopted by constraint %d: %w", parentOID, err)
	}
	defer rows.Close()
	found := make(map[uint32][]adoptedFK, len(tree))
	for rows.Next() {
		var (
			leaf      uint32
			oid       *uint32
			validated *bool
		)
		if err := rows.Scan(&leaf, &oid, &validated); err != nil {
			return nil, fmt.Errorf("scan the partitions' foreign keys adopted by constraint %d: %w", parentOID, err)
		}
		if oid == nil {
			continue
		}
		found[leaf] = append(found[leaf], adoptedFK{oid: *oid, validated: deref(validated)})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list the partitions' foreign keys adopted by constraint %d: %w", parentOID, err)
	}
	return found, nil
}
