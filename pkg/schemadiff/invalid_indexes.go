package schemadiff

import (
	"context"
	"fmt"
)

// InvalidIndex is an index in the catalog that its table does not deliver.
type InvalidIndex struct {
	// Table is the table the index is on: a plain table, a partition, or a
	// partitioned parent.
	Table string
	// Name is the index's own name.
	Name string
	// Unique reports whether the index enforces uniqueness, so rebuilding it
	// fails while duplicate rows exist.
	Unique bool
	// Partition reports whether Table is a partition of another table.
	Partition bool
	// Unattached names, for an index on a partitioned parent, each partition
	// with no valid index attached to it. Such a parent index stays invalid
	// until every partition has one. It is empty for any other table.
	Unattached []string
}

// Partitioned reports whether the index is on a partitioned parent, which is
// invalid while a partition has no index attached to it rather than because a
// build did not finish.
func (ix InvalidIndex) Partitioned() bool { return len(ix.Unattached) > 0 }

// listInvalidIndexesSQL lists every invalid index on a table in the schema
// that is not owned by an extension. For a partitioned parent it also names
// the partitions with no valid index attached to the parent's index.
//
// INV: CO-9 — every catalog name in this query is pg_catalog-qualified.
const listInvalidIndexesSQL = `
	SELECT t.relname, ic.relname, i.indisunique, t.relispartition,
	       CASE WHEN t.relkind OPERATOR(pg_catalog.=) 'p' THEN ARRAY(
	           SELECT pc.relname
	           FROM pg_catalog.pg_inherits inh
	           JOIN pg_catalog.pg_class pc ON pc.oid OPERATOR(pg_catalog.=) inh.inhrelid
	           WHERE inh.inhparent OPERATOR(pg_catalog.=) t.oid
	             AND NOT EXISTS (
	                 SELECT 1
	                 FROM pg_catalog.pg_inherits ii
	                 JOIN pg_catalog.pg_index ci ON ci.indexrelid OPERATOR(pg_catalog.=) ii.inhrelid
	                 WHERE ii.inhparent OPERATOR(pg_catalog.=) i.indexrelid
	                   AND ci.indrelid OPERATOR(pg_catalog.=) pc.oid
	                   AND ci.indisvalid)
	           ORDER BY pc.relname)
	       ELSE '{}'::pg_catalog.name[] END
	FROM pg_catalog.pg_index i
	JOIN pg_catalog.pg_class ic ON ic.oid OPERATOR(pg_catalog.=) i.indexrelid
	JOIN pg_catalog.pg_class t ON t.oid OPERATOR(pg_catalog.=) i.indrelid
	JOIN pg_catalog.pg_namespace n ON n.oid OPERATOR(pg_catalog.=) t.relnamespace
	WHERE n.nspname OPERATOR(pg_catalog.=) $1
	  AND NOT i.indisvalid
	  AND (t.relkind OPERATOR(pg_catalog.=) 'r' OR t.relkind OPERATOR(pg_catalog.=) 'p')
	  AND NOT EXISTS (
	      SELECT 1
	      FROM pg_catalog.pg_depend d
	      WHERE d.classid OPERATOR(pg_catalog.=) 'pg_catalog.pg_class'::pg_catalog.regclass
	        AND d.objid OPERATOR(pg_catalog.=) t.oid
	        AND d.deptype OPERATOR(pg_catalog.=) 'e')
	ORDER BY t.relname, ic.relname`

// ListInvalidIndexes returns every invalid index on the schema's tables,
// partitions included, ordered by table and index. A pulled baseline leaves
// these out or refuses their table, so a caller lists them for the operator
// with their fix. The copy-and-swap route's own tables are left out, as
// ListManagedTables leaves them out.
func ListInvalidIndexes(ctx context.Context, q Querier, schema string) ([]InvalidIndex, error) {
	rows, err := q.Query(ctx, listInvalidIndexesSQL, schema)
	if err != nil {
		return nil, fmt.Errorf("list invalid indexes in schema %q: %w", schema, err)
	}
	defer rows.Close()
	var out []InvalidIndex
	for rows.Next() {
		var ix InvalidIndex
		if err := rows.Scan(&ix.Table, &ix.Name, &ix.Unique, &ix.Partition, &ix.Unattached); err != nil {
			return nil, fmt.Errorf("scan invalid index in schema %q: %w", schema, err)
		}
		if IsEngineRelationName(ix.Table) {
			continue
		}
		if len(ix.Unattached) == 0 {
			ix.Unattached = nil
		}
		out = append(out, ix)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read invalid indexes in schema %q: %w", schema, err)
	}
	return out, nil
}
