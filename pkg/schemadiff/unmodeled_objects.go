package schemadiff

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5/pgxpool"
)

// UnmodeledKind names a kind of schema object the declarative model does not
// carry.
type UnmodeledKind string

// The kinds of object ListUnmodeledObjects reports.
const (
	// UnmodeledSequence is a sequence no column carries, such as one an
	// application calls with nextval itself, or one OWNED BY a column whose
	// default does not call it. A serial's or identity column's sequence is
	// modeled with its column.
	UnmodeledSequence UnmodeledKind = "sequence"
	// UnmodeledView is a view.
	UnmodeledView UnmodeledKind = "view"
	// UnmodeledMaterializedView is a materialized view.
	UnmodeledMaterializedView UnmodeledKind = "materialized view"
	// UnmodeledForeignTable is a foreign table.
	UnmodeledForeignTable UnmodeledKind = "foreign table"
	// UnmodeledDomain is a domain type.
	UnmodeledDomain UnmodeledKind = "domain"
	// UnmodeledCompositeType is a standalone composite type (CREATE TYPE ...
	// AS), not the row type every table has.
	UnmodeledCompositeType UnmodeledKind = "composite type"
	// UnmodeledRangeType is a range type. The multirange type PostgreSQL
	// creates with it is not reported separately.
	UnmodeledRangeType UnmodeledKind = "range type"
	// UnmodeledCollation is a collation.
	UnmodeledCollation UnmodeledKind = "collation"
	// UnmodeledFunction is a function, procedure, or aggregate.
	UnmodeledFunction UnmodeledKind = "function"
	// UnmodeledTrigger is a trigger on a table, named with its table, since
	// trigger names are unique only per table. Triggers PostgreSQL creates
	// to enforce a foreign key are not reported, and neither are the clones
	// of a partitioned table's trigger on its partitions, which come with
	// the parent's.
	UnmodeledTrigger UnmodeledKind = "trigger"
	// UnmodeledRule is a rewrite rule on a table, named with its table. The
	// rule that defines a view is part of the view.
	UnmodeledRule UnmodeledKind = "rule"
	// UnmodeledStatistics is an extended statistics object (CREATE
	// STATISTICS).
	UnmodeledStatistics UnmodeledKind = "statistics"
)

// UnmodeledObject is one schema object outside the declarative model.
type UnmodeledObject struct {
	Kind UnmodeledKind
	// Name is the object's name within its schema. A function's name is
	// followed by its argument types, since an overloaded name is several
	// functions.
	Name string
}

// listUnmodeledObjectsSQL lists every object of a schema the declarative
// model does not carry, except extension members, which belong to their
// extension, and objects internal to another (a range type's multirange
// and constructor functions, an identity sequence, a composite type's
// relation, which the type itself stands for, a view's defining rule, a
// foreign key's triggers). Each arm excludes what the model already
// carries: an enum is modeled, a serial's or identity column's sequence
// travels with its column, and the row type of a table, view, or sequence
// is part of that relation. A sequence counts as a serial's under the rule
// the column introspection uses: OWNED BY the column, whose default calls
// it.
const listUnmodeledObjectsSQL = `
	WITH ns AS (
	    SELECT n.oid FROM pg_catalog.pg_namespace n WHERE n.nspname OPERATOR(pg_catalog.=) $1
	),
	objects AS (
	    SELECT 'pg_catalog.pg_class'::pg_catalog.regclass AS classid, c.oid AS objid,
	           CASE c.relkind
	               WHEN 'S' THEN 'sequence'
	               WHEN 'v' THEN 'view'
	               WHEN 'm' THEN 'materialized view'
	               WHEN 'f' THEN 'foreign table'
	           END AS kind,
	           c.relname::pg_catalog.text AS name
	    FROM pg_catalog.pg_class c
	    WHERE c.relnamespace OPERATOR(pg_catalog.=) (SELECT oid FROM ns)
	      AND c.relkind OPERATOR(pg_catalog.=) ANY (ARRAY['S', 'v', 'm', 'f']::pg_catalog."char"[])
	      AND NOT (c.relkind OPERATOR(pg_catalog.=) 'S' AND EXISTS (
	          SELECT 1
	          FROM pg_catalog.pg_depend own
	          WHERE own.classid OPERATOR(pg_catalog.=) 'pg_catalog.pg_class'::pg_catalog.regclass
	            AND own.objid OPERATOR(pg_catalog.=) c.oid
	            AND own.refclassid OPERATOR(pg_catalog.=) 'pg_catalog.pg_class'::pg_catalog.regclass
	            AND own.refobjsubid OPERATOR(pg_catalog.>) 0
	            AND (own.deptype OPERATOR(pg_catalog.=) 'i'
	                 OR (own.deptype OPERATOR(pg_catalog.=) 'a' AND EXISTS (
	                     SELECT 1
	                     FROM pg_catalog.pg_attrdef ad
	                     JOIN pg_catalog.pg_depend dep
	                       ON dep.classid OPERATOR(pg_catalog.=) 'pg_catalog.pg_attrdef'::pg_catalog.regclass
	                      AND dep.objid OPERATOR(pg_catalog.=) ad.oid
	                     WHERE ad.adrelid OPERATOR(pg_catalog.=) own.refobjid
	                       AND ad.adnum OPERATOR(pg_catalog.=) own.refobjsubid
	                       AND dep.refclassid OPERATOR(pg_catalog.=) 'pg_catalog.pg_class'::pg_catalog.regclass
	                       AND dep.refobjid OPERATOR(pg_catalog.=) c.oid)))))
	    UNION ALL
	    SELECT 'pg_catalog.pg_type'::pg_catalog.regclass, t.oid,
	           CASE t.typtype WHEN 'd' THEN 'domain' WHEN 'r' THEN 'range type' WHEN 'c' THEN 'composite type' END,
	           t.typname::pg_catalog.text
	    FROM pg_catalog.pg_type t
	    WHERE t.typnamespace OPERATOR(pg_catalog.=) (SELECT oid FROM ns)
	      AND (t.typtype OPERATOR(pg_catalog.=) ANY (ARRAY['d', 'r']::pg_catalog."char"[])
	           OR (t.typtype OPERATOR(pg_catalog.=) 'c' AND EXISTS (
	               SELECT 1
	               FROM pg_catalog.pg_class r
	               WHERE r.oid OPERATOR(pg_catalog.=) t.typrelid
	                 AND r.relkind OPERATOR(pg_catalog.=) 'c')))
	    UNION ALL
	    SELECT 'pg_catalog.pg_collation'::pg_catalog.regclass, co.oid, 'collation', co.collname::pg_catalog.text
	    FROM pg_catalog.pg_collation co
	    WHERE co.collnamespace OPERATOR(pg_catalog.=) (SELECT oid FROM ns)
	    UNION ALL
	    SELECT 'pg_catalog.pg_proc'::pg_catalog.regclass, p.oid, 'function',
	           p.proname::pg_catalog.text OPERATOR(pg_catalog.||) '(' OPERATOR(pg_catalog.||)
	               pg_catalog.pg_get_function_identity_arguments(p.oid) OPERATOR(pg_catalog.||) ')'
	    FROM pg_catalog.pg_proc p
	    WHERE p.pronamespace OPERATOR(pg_catalog.=) (SELECT oid FROM ns)
	    UNION ALL
	    SELECT 'pg_catalog.pg_trigger'::pg_catalog.regclass, tg.oid, 'trigger',
	           tg.tgname::pg_catalog.text OPERATOR(pg_catalog.||) ' on ' OPERATOR(pg_catalog.||) r.relname::pg_catalog.text
	    FROM pg_catalog.pg_trigger tg
	    JOIN pg_catalog.pg_class r ON r.oid OPERATOR(pg_catalog.=) tg.tgrelid
	    WHERE r.relnamespace OPERATOR(pg_catalog.=) (SELECT oid FROM ns)
	      AND NOT tg.tgisinternal
	      AND tg.tgparentid OPERATOR(pg_catalog.=) 0
	    UNION ALL
	    SELECT 'pg_catalog.pg_rewrite'::pg_catalog.regclass, rw.oid, 'rule',
	           rw.rulename::pg_catalog.text OPERATOR(pg_catalog.||) ' on ' OPERATOR(pg_catalog.||) r.relname::pg_catalog.text
	    FROM pg_catalog.pg_rewrite rw
	    JOIN pg_catalog.pg_class r ON r.oid OPERATOR(pg_catalog.=) rw.ev_class
	    WHERE r.relnamespace OPERATOR(pg_catalog.=) (SELECT oid FROM ns)
	      AND rw.rulename OPERATOR(pg_catalog.<>) '_RETURN'
	    UNION ALL
	    SELECT 'pg_catalog.pg_statistic_ext'::pg_catalog.regclass, st.oid, 'statistics', st.stxname::pg_catalog.text
	    FROM pg_catalog.pg_statistic_ext st
	    WHERE st.stxnamespace OPERATOR(pg_catalog.=) (SELECT oid FROM ns)
	)
	SELECT o.kind, o.name
	FROM objects o
	WHERE NOT EXISTS (
	    SELECT 1
	    FROM pg_catalog.pg_depend e
	    WHERE e.classid OPERATOR(pg_catalog.=) o.classid
	      AND e.objid OPERATOR(pg_catalog.=) o.objid
	      AND e.deptype OPERATOR(pg_catalog.=) ANY (ARRAY['e', 'i']::pg_catalog."char"[])
	)
	ORDER BY o.kind, o.name`

// ListUnmodeledObjects returns the objects of a live PostgreSQL schema that
// no desired file can declare, sorted by kind and then name: sequences no
// column carries, views, materialized views, foreign tables, domains,
// standalone composite and range types, collations, functions, triggers,
// rules, and extended statistics. A
// database built from the schema's desired files lacks every one of them,
// so a caller that turns a live schema into files (an initial pull) reports
// them for the owner to create some other way, instead of leaving them out
// in silence. Extension members are not listed; they come with their
// extension.
//
// Every catalog relation, operator, and type in the query is pg_catalog
// qualified (CO-9), so a search_path that lists a user schema ahead of
// pg_catalog cannot change the answer.
func ListUnmodeledObjects(ctx context.Context, pool *pgxpool.Pool, schema string) ([]UnmodeledObject, error) {
	rows, err := pool.Query(ctx, listUnmodeledObjectsSQL, schema)
	if err != nil {
		return nil, fmt.Errorf("list unmodeled objects in schema %q: %w", schema, err)
	}
	defer rows.Close()

	objects := make([]UnmodeledObject, 0)
	for rows.Next() {
		var kind, name string
		if err := rows.Scan(&kind, &name); err != nil {
			return nil, fmt.Errorf("scan unmodeled object in schema %q: %w", schema, err)
		}
		objects = append(objects, UnmodeledObject{Kind: UnmodeledKind(kind), Name: name})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read unmodeled objects in schema %q: %w", schema, err)
	}
	return objects, nil
}
