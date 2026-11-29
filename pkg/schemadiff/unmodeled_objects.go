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
	// UnmodeledSequence is a sequence no table column owns, such as one an
	// application calls with nextval itself. A column-owned sequence is
	// modeled with its column (serial or identity).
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
// relation, which the type itself stands for). Each arm excludes what the model already carries: an enum is
// modeled, a column-owned sequence travels with its column, and the row type
// of a table, view, or sequence is part of that relation.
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
	            AND own.deptype OPERATOR(pg_catalog.=) ANY (ARRAY['a', 'i']::pg_catalog."char"[])))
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
// column owns, views, materialized views, foreign tables, domains,
// standalone composite and range types, collations, and functions. A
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
