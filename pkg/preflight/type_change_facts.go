package preflight

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// SessionTimeZone returns the TimeZone setting a session on pool runs
// with: the zone ALTER COLUMN TYPE reads each value in when it converts a
// timestamp column to timestamptz, or a timestamptz column to timestamp.
func SessionTimeZone(ctx context.Context, pool *pgxpool.Pool) (string, error) {
	var zone string
	if err := pool.QueryRow(ctx, "SELECT pg_catalog.current_setting('TimeZone')").Scan(&zone); err != nil {
		return "", fmt.Errorf("read the session time zone: %w", err)
	}
	return zone, nil
}

// UTCTimeZone reports whether zone is one of the names PostgreSQL resolves
// to UTC with no offset and no daylight saving time. The set is
// deliberately narrow: a zone that is not on it is treated as one that
// moves the stored values. The planner and the executor both decide with
// it, so a change planned to relabel is never refused at execution for a
// zone the planner accepted.
func UTCTimeZone(zone string) bool {
	switch zone {
	case "UTC", "Etc/UTC":
		return true
	}
	return false
}

// KeyedColumns names the columns of schema.table that an index or a
// foreign key reads, on the table or on any of its partitions or
// inheritance children, since a type change on the table changes the
// column there too. A change between timestamp and timestamptz rebuilds
// every index on the column and rechecks every foreign key the column is
// part of under its exclusive lock, so a column in this set never relabels.
//
// Three catalog records cover the readers. A plain index depends on each
// column it reads, as a key, in an expression, or in a predicate. An index
// that backs a primary key, unique, or exclusion constraint depends on the
// constraint instead, and the constraint depends on the columns, so the
// index's own key columns are read from pg_index and the constraint's
// columns, expressions and predicate from its dependencies. A foreign key
// on the table depends on each of its referencing columns the same way.
func KeyedColumns(ctx context.Context, pool *pgxpool.Pool, schema, table string) (map[string]bool, error) {
	// INV: CO-9 — every function, operator, and relation is
	// pg_catalog-qualified, and the table is found by name, not through
	// the session search_path.
	const q = `
		WITH RECURSIVE tree(relid) AS (
			SELECT c.oid
			FROM pg_catalog.pg_class c
			JOIN pg_catalog.pg_namespace n ON n.oid OPERATOR(pg_catalog.=) c.relnamespace
			WHERE n.nspname OPERATOR(pg_catalog.=) $1 AND c.relname OPERATOR(pg_catalog.=) $2
			UNION
			SELECT i.inhrelid
			FROM pg_catalog.pg_inherits i
			JOIN tree t ON i.inhparent OPERATOR(pg_catalog.=) t.relid
		)
		SELECT DISTINCT a.attname
		FROM tree t
		JOIN pg_catalog.pg_attribute a
		  ON a.attrelid OPERATOR(pg_catalog.=) t.relid
		 AND a.attnum OPERATOR(pg_catalog.>) 0
		 AND NOT a.attisdropped
		WHERE EXISTS (
			SELECT FROM pg_catalog.pg_index x
			WHERE x.indrelid OPERATOR(pg_catalog.=) t.relid
			  AND a.attnum OPERATOR(pg_catalog.=) ANY (x.indkey::pg_catalog.int2[])
		) OR EXISTS (
			SELECT FROM pg_catalog.pg_depend d
			JOIN pg_catalog.pg_index x ON x.indexrelid OPERATOR(pg_catalog.=) d.objid
			WHERE d.classid OPERATOR(pg_catalog.=) 'pg_catalog.pg_class'::pg_catalog.regclass
			  AND d.refclassid OPERATOR(pg_catalog.=) 'pg_catalog.pg_class'::pg_catalog.regclass
			  AND d.refobjid OPERATOR(pg_catalog.=) t.relid
			  AND d.refobjsubid OPERATOR(pg_catalog.=) a.attnum
		) OR EXISTS (
			SELECT FROM pg_catalog.pg_depend d
			JOIN pg_catalog.pg_constraint k ON k.oid OPERATOR(pg_catalog.=) d.objid
			WHERE d.classid OPERATOR(pg_catalog.=) 'pg_catalog.pg_constraint'::pg_catalog.regclass
			  AND d.refclassid OPERATOR(pg_catalog.=) 'pg_catalog.pg_class'::pg_catalog.regclass
			  AND d.refobjid OPERATOR(pg_catalog.=) t.relid
			  AND d.refobjsubid OPERATOR(pg_catalog.=) a.attnum
			  AND k.conrelid OPERATOR(pg_catalog.=) t.relid
			  AND k.contype OPERATOR(pg_catalog.=) ANY (ARRAY['p', 'u', 'x', 'f']::"char"[])
		)`
	rows, err := pool.Query(ctx, q, schema, table)
	if err != nil {
		return nil, fmt.Errorf("read the keyed columns of %s: %w", qualifiedName(schema, table), err)
	}
	names, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("read the keyed columns of %s: %w", qualifiedName(schema, table), err)
	}
	keyed := make(map[string]bool, len(names))
	for _, name := range names {
		keyed[name] = true
	}
	return keyed, nil
}

// PartitionedIndex is a partitioned index that reads a column of a
// partitioned table, as PartitionedIndexes reads it.
type PartitionedIndex struct {
	// Name is the index, schema-qualified with every identifier quoted, as
	// DROP INDEX takes it.
	Name string `json:"name"`
	// Kind says whether the index stands alone, plain or unique, or backs a
	// constraint.
	Kind PartitionedIndexKind `json:"kind"`
	// Constraint is the primary key, unique, or exclusion constraint the
	// index backs, with its identifier quoted; empty unless Kind is
	// PartitionedIndexConstraint.
	Constraint string `json:"constraint,omitempty"`
}

// PartitionedIndexKind is the kind of a PartitionedIndex: what dropping it
// for a while would give up.
type PartitionedIndexKind string

const (
	// PartitionedIndexPlain is a standalone index that enforces nothing,
	// so dropping it for a while gives up only the lookups it answers.
	PartitionedIndexPlain PartitionedIndexKind = "plain"
	// PartitionedIndexUnique is a standalone unique index (pg_index's
	// indisunique): while it is gone duplicates can be written, and its
	// rebuild then fails on them.
	PartitionedIndexUnique PartitionedIndexKind = "unique"
	// PartitionedIndexConstraint is the index a primary key, unique, or
	// exclusion constraint is backed by (pg_constraint's conindid), which
	// PostgreSQL drops only with its constraint.
	PartitionedIndexConstraint PartitionedIndexKind = "constraint"
)

// Droppable reports whether the index can be dropped for a while and
// recreated without giving up a rule the table enforces: only a plain one.
func (x PartitionedIndex) Droppable() bool {
	return x.Kind == PartitionedIndexPlain
}

// PartitionedIndexes maps each column of the partitioned table schema.table
// that a partitioned index reads, as a key or in an expression or
// predicate, to those indexes, by name, whether the index stands alone or
// backs a constraint, on the table or on any partitioned table below it,
// since a type change on the table changes the column there too; it is
// empty for a table that is not partitioned. A type change on such a
// column rebuilds every partition's index attached to that partitioned
// index, under the change's exclusive lock on the whole tree, even when
// PostgreSQL relabels the column in place. A plain table's index on the
// column is kept, and so are a leaf partition's own index and an
// inheritance child's. A partitioned index attached to one above it is
// named by that one, which a DROP INDEX takes with it, and not on its own.
// So for a table that is itself a partition, an index attached to one of
// its parent's is not named; PostgreSQL refuses a type change on its
// inherited columns (42P16) before changing anything.
func PartitionedIndexes(ctx context.Context, pool *pgxpool.Pool, schema, table string) (map[string][]PartitionedIndex, error) {
	// INV: CO-9 — every function, operator, and relation is
	// pg_catalog-qualified, and the table is found by name, not through
	// the session search_path.
	const q = `
		WITH RECURSIVE tree(relid) AS (
			SELECT c.oid
			FROM pg_catalog.pg_class c
			JOIN pg_catalog.pg_namespace n ON n.oid OPERATOR(pg_catalog.=) c.relnamespace
			WHERE n.nspname OPERATOR(pg_catalog.=) $1 AND c.relname OPERATOR(pg_catalog.=) $2
			  AND c.relkind OPERATOR(pg_catalog.=) 'p'
			UNION
			SELECT i.inhrelid
			FROM pg_catalog.pg_inherits i
			JOIN tree t ON i.inhparent OPERATOR(pg_catalog.=) t.relid
			JOIN pg_catalog.pg_class c ON c.oid OPERATOR(pg_catalog.=) i.inhrelid
			WHERE c.relkind OPERATOR(pg_catalog.=) 'p'
		)
		SELECT DISTINCT
		       a.attname::pg_catalog.text,
		       n.nspname::pg_catalog.text,
		       i.relname::pg_catalog.text,
		       x.indisunique,
		       COALESCE(k.conname::pg_catalog.text, '')
		FROM tree t
		JOIN pg_catalog.pg_index x ON x.indrelid OPERATOR(pg_catalog.=) t.relid
		JOIN pg_catalog.pg_class i ON i.oid OPERATOR(pg_catalog.=) x.indexrelid
		JOIN pg_catalog.pg_namespace n ON n.oid OPERATOR(pg_catalog.=) i.relnamespace
		JOIN pg_catalog.pg_attribute a
		  ON a.attrelid OPERATOR(pg_catalog.=) t.relid
		 AND a.attnum OPERATOR(pg_catalog.>) 0
		 AND NOT a.attisdropped
		LEFT JOIN pg_catalog.pg_constraint k
		  ON k.conindid OPERATOR(pg_catalog.=) x.indexrelid
		 AND k.conrelid OPERATOR(pg_catalog.=) t.relid
		 AND k.contype OPERATOR(pg_catalog.=) ANY (ARRAY['p', 'u', 'x']::pg_catalog."char"[])
		WHERE i.relkind OPERATOR(pg_catalog.=) 'I'
		  AND NOT EXISTS (
			SELECT FROM pg_catalog.pg_inherits h
			WHERE h.inhrelid OPERATOR(pg_catalog.=) x.indexrelid
		  )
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
		ORDER BY 1, 2, 3`
	rows, err := pool.Query(ctx, q, schema, table)
	if err != nil {
		return nil, fmt.Errorf("read the partitioned indexes of %s: %w", qualifiedName(schema, table), err)
	}
	indexes := map[string][]PartitionedIndex{}
	var column, indexSchema, index, constraint string
	var unique bool
	_, err = pgx.ForEachRow(rows, []any{&column, &indexSchema, &index, &unique, &constraint}, func() error {
		name := pgx.Identifier{indexSchema, index}.Sanitize()
		indexes[column] = append(indexes[column], partitionedIndex(name, unique, constraint))
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("read the partitioned indexes of %s: %w", qualifiedName(schema, table), err)
	}
	return indexes, nil
}

// partitionedIndex is the PartitionedIndex the catalog row describes: the
// constraint an index backs decides its kind before its uniqueness does,
// since a primary key's index is unique too.
func partitionedIndex(name string, unique bool, constraint string) PartitionedIndex {
	switch {
	case constraint != "":
		return PartitionedIndex{Name: name, Kind: PartitionedIndexConstraint, Constraint: pgx.Identifier{constraint}.Sanitize()}
	case unique:
		return PartitionedIndex{Name: name, Kind: PartitionedIndexUnique}
	default:
		return PartitionedIndex{Name: name, Kind: PartitionedIndexPlain}
	}
}
