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
	// Partitioned reports whether Table is a partitioned parent. Its index is
	// invalid while a partition has no valid index attached to it, rather
	// than because a build did not finish.
	Partitioned bool
	// Unattached names, for an index on a partitioned parent, each partition
	// with no valid index attached to it. It is empty for any other table.
	Unattached []string
	// Ready is pg_index.indisready. The server maintains a ready index on
	// every write, so a ready unique index still rejects writes that repeat
	// its key while it is invalid. A build that failed before its index
	// became ready leaves one no write touches.
	Ready bool
	// Bytes is the index's own size on disk, as pg_relation_size reports it.
	// A ready index costs a write to every row change while it serves no
	// read, and a large one is the size a rebuild has to write again. An index
	// on a partitioned parent has no storage of its own, so its Bytes is zero;
	// each partition's index reports its own. Reading it opens the index
	// under ACCESS SHARE, so the listing waits behind a session holding the
	// index under ACCESS EXCLUSIVE, such as a DROP INDEX or a REINDEX that is
	// not concurrent, and fails once the session's lock_timeout runs out.
	Bytes int64
	// ReindexOf names the valid index on the same table this index is a copy
	// of, when it is one REINDEX CONCURRENTLY built or retired: the server
	// names those copies after the index with a _ccnew or _ccold suffix, and
	// a number when that name is taken, truncating the index's name to fit,
	// and gives a copy its index's definition. A reindex that was cancelled
	// or failed leaves the copy invalid beside the index it rebuilt, and once
	// no reindex is running (BuilderPID), dropping the copy is the whole fix.
	// It is set while a reindex of the table is still running too, since the
	// catalog looks the same; that reindex is the copy's BuilderPID. It is
	// empty for any other invalid index: one whose name or definition matches
	// no valid index, or whose name fits more than one.
	ReindexOf string
	// BuilderPID is the backend building or reindexing this index right now,
	// as pg_stat_progress_create_index shows it, or zero when none is
	// visible. Dropping an index a backend is building races that build. For
	// a copy with a reindex suffix it is also any REINDEX CONCURRENTLY of its
	// table: the view names only the index that reindex is on now, and a
	// reindex of several indexes holds every copy until it finishes.
	BuilderPID uint32
	// BuilderObservable reports whether a zero BuilderPID means no backend
	// is building the index. It is false when this role cannot see every
	// index command in the database, because the view withholds another
	// role's command from a reader without pg_read_all_stats, or when the
	// session does not track activity; a build may then be running unseen.
	BuilderObservable bool
}

// listInvalidIndexesSQL lists every invalid index on a table in the schema
// that is not owned by an extension. For a partitioned parent it also names
// the partitions with no valid index attached to the parent's index. The
// builder columns follow the executor's inspection of one invalid index: a
// build reports its index's OID in pg_stat_progress_create_index as soon as
// the entry exists, and a progress row in this database whose table the view
// withholds is a command this role cannot see, which may be building any of
// these indexes. Progress rows are cluster-wide, so both are scoped to the
// current database. A copy with a reindex suffix also counts a REINDEX
// CONCURRENTLY of its table as its builder, since the view names only the
// index such a reindex is on now.
//
// cc reads the copy's name once: its base, the name without the suffix, and
// whether the server may have truncated the index's name to make it, which
// it does only when the copy's name is within one multibyte character of the
// 63-byte identifier limit. The reindexed index is a valid index on the
// table whose name is the base, or, when there is none and the name may be
// truncated, the one whose name starts with it. It must also have the copy's
// definition, which a reindex copies: pg_get_indexdef reads the same for both
// once the copy's name is swapped for the index's, so a failed build of a
// different index under a copy's name names none.
//
// INV: CO-9 — every catalog name in this query is pg_catalog-qualified.
const listInvalidIndexesSQL = `
	SELECT t.relname, ic.relname, i.indisunique, t.relispartition,
	       t.relkind OPERATOR(pg_catalog.=) 'p', i.indisready,
	       pg_catalog.pg_relation_size(ic.oid),
	       (WITH same AS (
	            SELECT vc.relname::pg_catalog.text AS name,
	                   vc.relname::pg_catalog.text OPERATOR(pg_catalog.=) cc.base AS exact
	              FROM pg_catalog.pg_index vi
	              JOIN pg_catalog.pg_class vc ON vc.oid OPERATOR(pg_catalog.=) vi.indexrelid
	             WHERE vi.indrelid OPERATOR(pg_catalog.=) t.oid
	               AND vi.indisvalid
	               AND pg_catalog.pg_get_indexdef(vi.indexrelid, 0, true) OPERATOR(pg_catalog.=)
	                   pg_catalog.replace(pg_catalog.pg_get_indexdef(i.indexrelid, 0, true),
	                                      pg_catalog.quote_ident(ic.relname::pg_catalog.text), pg_catalog.quote_ident(vc.relname::pg_catalog.text))
	               AND (vc.relname::pg_catalog.text OPERATOR(pg_catalog.=) cc.base
	                    OR (cc.may_be_truncated AND pg_catalog.starts_with(vc.relname::pg_catalog.text, cc.base))))
	        SELECT CASE WHEN pg_catalog.count(*) OPERATOR(pg_catalog.=) 1 THEN pg_catalog.min(same.name) END
	          FROM same
	         WHERE cc.is_copy
	           AND (same.exact OR NOT EXISTS (SELECT 1 FROM same e WHERE e.exact))),
	       (SELECT p.pid
	          FROM pg_catalog.pg_stat_progress_create_index p
	         WHERE p.datname OPERATOR(pg_catalog.=) pg_catalog.current_database()
	           AND (p.index_relid OPERATOR(pg_catalog.=) ic.oid
	                OR (cc.is_copy
	                    AND p.relid OPERATOR(pg_catalog.=) t.oid
	                    AND p.command OPERATOR(pg_catalog.=) 'REINDEX CONCURRENTLY'))
	         ORDER BY p.pid
	         LIMIT 1),
	       NOT EXISTS (
	           SELECT 1
	           FROM pg_catalog.pg_stat_progress_create_index p
	           WHERE p.datname OPERATOR(pg_catalog.=) pg_catalog.current_database()
	             AND p.relid IS NULL)
	         AND pg_catalog.current_setting('track_activities') OPERATOR(pg_catalog.=) 'on',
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
	CROSS JOIN LATERAL (
	    SELECT ic.relname OPERATOR(pg_catalog.~) '_cc(new|old)[0-9]*$' AS is_copy,
	           pg_catalog.regexp_replace(ic.relname::pg_catalog.text, '_cc(new|old)[0-9]*$', '') AS base,
	           pg_catalog.octet_length(ic.relname::pg_catalog.text) OPERATOR(pg_catalog.>=) 60 AS may_be_truncated) cc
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
// ListManagedTables leaves them out. Measuring each index's Bytes takes
// ACCESS SHARE on it, so the call waits behind a session that holds an
// invalid index exclusively, up to the session's lock_timeout. An index that
// session drops while the call waits is gone, so it is not listed.
func ListInvalidIndexes(ctx context.Context, q Querier, schema string) ([]InvalidIndex, error) {
	rows, err := q.Query(ctx, listInvalidIndexesSQL, schema)
	if err != nil {
		return nil, fmt.Errorf("list invalid indexes in schema %q: %w", schema, err)
	}
	defer rows.Close()
	var out []InvalidIndex
	for rows.Next() {
		var (
			ix         InvalidIndex
			bytes      *int64
			reindexOf  *string
			builderPID *int32
		)
		if err := rows.Scan(&ix.Table, &ix.Name, &ix.Unique, &ix.Partition, &ix.Partitioned, &ix.Ready, &bytes, &reindexOf, &builderPID, &ix.BuilderObservable, &ix.Unattached); err != nil {
			return nil, fmt.Errorf("scan invalid index in schema %q: %w", schema, err)
		}
		if bytes == nil {
			// pg_relation_size reads NULL for an index another transaction
			// dropped after this query's snapshot listed it: it no longer
			// exists, so there is nothing to report or fix.
			continue
		}
		ix.Bytes = *bytes
		if reindexOf != nil {
			ix.ReindexOf = *reindexOf
		}
		if builderPID != nil && *builderPID > 0 {
			ix.BuilderPID = uint32(*builderPID)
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
