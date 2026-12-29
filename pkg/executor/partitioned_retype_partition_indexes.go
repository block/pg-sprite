package executor

import (
	"context"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
)

// A partition's own index, one attached to no partitioned index, is outside
// every tree the retype carries across, and the statement relabels it in
// place with its partition only when it is a valid index whose key columns
// are all it reads. ALTER COLUMN TYPE rebuilds one with an expression or a
// predicate that reads a retyped column, and one that is invalid, under the
// tree's ACCESS EXCLUSIVE lock, so the swap's storage check would roll the
// run back after every copy was built. The retype refuses such an index
// before it builds the first copy, and the swap checks again under its lock.

// retypePartitionIndexesSQL selects, in table then index name order, every
// index on the table $1 or a table below it, attached to no partitioned
// index, that reads one of the columns named in $2 as a key or in an
// expression or predicate, and that has an expression or a predicate or is
// invalid: the partition indexes the retype of those columns rebuilds.
const retypePartitionIndexesSQL = `
		WITH RECURSIVE tree(relid) AS (
			SELECT $1::pg_catalog.oid
			UNION
			SELECT i.inhrelid
			FROM pg_catalog.pg_inherits i
			JOIN tree t ON i.inhparent OPERATOR(pg_catalog.=) t.relid
		)
		SELECT ns.nspname, ic.relname, tc.relname,
		       (x.indexprs IS NOT NULL OR x.indpred IS NOT NULL)
		FROM tree t
		JOIN pg_catalog.pg_index x ON x.indrelid OPERATOR(pg_catalog.=) t.relid
		JOIN pg_catalog.pg_class ic ON ic.oid OPERATOR(pg_catalog.=) x.indexrelid
		JOIN pg_catalog.pg_namespace ns ON ns.oid OPERATOR(pg_catalog.=) ic.relnamespace
		JOIN pg_catalog.pg_class tc ON tc.oid OPERATOR(pg_catalog.=) x.indrelid
		WHERE ic.relkind OPERATOR(pg_catalog.=) 'i'
		  AND (x.indexprs IS NOT NULL OR x.indpred IS NOT NULL OR NOT x.indisvalid)
		  AND NOT EXISTS (
			SELECT FROM pg_catalog.pg_inherits h
			WHERE h.inhrelid OPERATOR(pg_catalog.=) x.indexrelid
		  )
		  AND EXISTS (
			SELECT FROM pg_catalog.pg_attribute a
			WHERE a.attrelid OPERATOR(pg_catalog.=) t.relid
			  AND a.attnum OPERATOR(pg_catalog.>) 0
			  AND a.attname OPERATOR(pg_catalog.=) ANY ($2::pg_catalog.text[])
			  AND (
				a.attnum OPERATOR(pg_catalog.=) ANY (x.indkey::pg_catalog.int2[])
				OR EXISTS (
					SELECT FROM pg_catalog.pg_depend d
					WHERE d.classid OPERATOR(pg_catalog.=) 'pg_catalog.pg_class'::pg_catalog.regclass
					  AND d.objid OPERATOR(pg_catalog.=) x.indexrelid
					  AND d.refclassid OPERATOR(pg_catalog.=) 'pg_catalog.pg_class'::pg_catalog.regclass
					  AND d.refobjid OPERATOR(pg_catalog.=) t.relid
					  AND d.refobjsubid OPERATOR(pg_catalog.=) a.attnum
				)
			  )
		  )
		ORDER BY tc.relname, ic.relname, x.indexrelid`

// rebuiltPartitionIndex is a partition index retypePartitionIndexesSQL
// selected.
type rebuiltPartitionIndex struct {
	schema, name, table string
	expression          bool
}

// readRebuiltPartitionIndexes reads the partition indexes on the tree under
// tableOID that the retype of columns would rebuild, leaving out the
// invalid ones the retype itself removes before it builds (ownDebris).
func readRebuiltPartitionIndexes(ctx context.Context, q querier, tableOID uint32, columns []string) ([]rebuiltPartitionIndex, error) {
	rows, err := q.Query(ctx, retypePartitionIndexesSQL, tableOID, columns)
	if err != nil {
		return nil, fmt.Errorf("list the partition indexes reading %s: %w", strings.Join(columns, ", "), err)
	}
	var (
		found []rebuiltPartitionIndex
		idx   rebuiltPartitionIndex
	)
	if _, err := pgx.ForEachRow(rows, []any{&idx.schema, &idx.name, &idx.table, &idx.expression}, func() error {
		if !ownDebris(idx.name) {
			found = append(found, idx)
		}
		return nil
	}); err != nil {
		return nil, fmt.Errorf("list the partition indexes reading %s: %w", strings.Join(columns, ", "), err)
	}
	return found, nil
}

// ownDebris reports whether name is one the retype's copy step removes
// when the index under it is invalid: a copy's name, which only a copy
// takes, or a recovery's quarantine name.
func ownDebris(name string) bool {
	return strings.HasPrefix(name, retypeCopyNamePrefix) || IsQuarantinedIndex(name)
}

// refuseRebuiltPartitionIndex refuses, with ErrRetypeIndexShape, the first
// of the partition indexes found, which read columns.
func refuseRebuiltPartitionIndex(found []rebuiltPartitionIndex, columns []string) error {
	if len(found) == 0 {
		return nil
	}
	idx := found[0]
	why := "is invalid"
	if idx.expression {
		why = "has an expression or a predicate that reads " + strings.Join(columns, ", ")
	}
	return fmt.Errorf("%w: %s on partition %s %s, so the retype rebuilds it under the table's lock; "+
		"drop it, or make it a plain index on the column, then rerun", ErrRetypeIndexShape, qualifiedName(idx.schema, idx.name), idx.table, why)
}

// requireNoRebuiltPartitionIndex refuses, with ErrRetypeIndexShape, the
// first partition index on the tree under tableOID that the retype of
// columns would rebuild.
func requireNoRebuiltPartitionIndex(ctx context.Context, q querier, tableOID uint32, columns []string) error {
	found, err := readRebuiltPartitionIndexes(ctx, q, tableOID, columns)
	if err != nil {
		return err
	}
	return refuseRebuiltPartitionIndex(found, columns)
}
