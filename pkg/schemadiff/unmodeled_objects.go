package schemadiff

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/dbconn"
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
	// UnmodeledPartition is a partition of a partitioned table, including
	// one that is itself partitioned. A desired file declares the
	// partitioned table alone. A foreign table attached as a partition is
	// listed as a foreign table.
	UnmodeledPartition UnmodeledKind = "partition"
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
	// UnmodeledBaseType is a base type (CREATE TYPE with input and output
	// functions). The array type PostgreSQL creates with every type is not
	// reported separately.
	UnmodeledBaseType UnmodeledKind = "base type"
	// UnmodeledOperator is an operator, named with its operand types, since
	// an overloaded name is several operators.
	UnmodeledOperator UnmodeledKind = "operator"
	// UnmodeledOperatorClass is an operator class, named with its index
	// access method.
	UnmodeledOperatorClass UnmodeledKind = "operator class"
	// UnmodeledOperatorFamily is an operator family, named with its index
	// access method. The family CREATE OPERATOR CLASS makes under the
	// class's own name comes with the class and is not reported.
	UnmodeledOperatorFamily UnmodeledKind = "operator family"
	// UnmodeledTextSearchConfiguration is a text search configuration.
	UnmodeledTextSearchConfiguration UnmodeledKind = "text search configuration"
	// UnmodeledTextSearchDictionary is a text search dictionary.
	UnmodeledTextSearchDictionary UnmodeledKind = "text search dictionary"
	// UnmodeledTextSearchParser is a text search parser.
	UnmodeledTextSearchParser UnmodeledKind = "text search parser"
	// UnmodeledTextSearchTemplate is a text search template.
	UnmodeledTextSearchTemplate UnmodeledKind = "text search template"
	// UnmodeledConversion is an encoding conversion.
	UnmodeledConversion UnmodeledKind = "conversion"
)

// UnmodeledObject is one schema object outside the declarative model.
type UnmodeledObject struct {
	Kind UnmodeledKind
	// Name is the object's name within its schema. A function's or
	// operator's name is followed by its argument types, since an
	// overloaded name is several objects; a type in the listed schema is
	// named unqualified and any other type qualified.
	Name string
}

// listUnmodeledObjectsSQL lists every object of a schema the declarative
// model does not carry, except extension members, which belong to their
// extension, and objects internal to another (a range type's multirange
// and constructor functions, an identity sequence, a composite type's
// relation, which the type itself stands for, a view's defining rule, a
// foreign key's triggers). An internal dependency of an object on a part of
// itself, such as a partitioned table's on its partition key columns, does
// not make it internal to another. Each arm excludes what the model already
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
	    SELECT 'pg_catalog.pg_class'::pg_catalog.regclass, c.oid, 'partition', c.relname::pg_catalog.text
	    FROM pg_catalog.pg_class c
	    WHERE c.relnamespace OPERATOR(pg_catalog.=) (SELECT oid FROM ns)
	      AND c.relispartition
	      AND c.relkind OPERATOR(pg_catalog.=) ANY (ARRAY['r', 'p']::pg_catalog."char"[])
	    UNION ALL
	    SELECT 'pg_catalog.pg_type'::pg_catalog.regclass, t.oid,
	           CASE t.typtype WHEN 'd' THEN 'domain' WHEN 'r' THEN 'range type' WHEN 'c' THEN 'composite type' WHEN 'b' THEN 'base type' END,
	           t.typname::pg_catalog.text
	    FROM pg_catalog.pg_type t
	    WHERE t.typnamespace OPERATOR(pg_catalog.=) (SELECT oid FROM ns)
	      AND (t.typtype OPERATOR(pg_catalog.=) ANY (ARRAY['d', 'r']::pg_catalog."char"[])
	           OR (t.typtype OPERATOR(pg_catalog.=) 'b' AND NOT EXISTS (
	               SELECT 1
	               FROM pg_catalog.pg_type e
	               WHERE e.typarray OPERATOR(pg_catalog.=) t.oid))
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
	    UNION ALL
	    SELECT 'pg_catalog.pg_operator'::pg_catalog.regclass, op.oid, 'operator',
	           op.oprname::pg_catalog.text OPERATOR(pg_catalog.||) '(' OPERATOR(pg_catalog.||)
	               CASE WHEN op.oprleft OPERATOR(pg_catalog.=) 0 THEN 'NONE' ELSE pg_catalog.format_type(op.oprleft, NULL) END
	               OPERATOR(pg_catalog.||) ', ' OPERATOR(pg_catalog.||)
	               pg_catalog.format_type(op.oprright, NULL) OPERATOR(pg_catalog.||) ')'
	    FROM pg_catalog.pg_operator op
	    WHERE op.oprnamespace OPERATOR(pg_catalog.=) (SELECT oid FROM ns)
	    UNION ALL
	    SELECT 'pg_catalog.pg_opclass'::pg_catalog.regclass, oc.oid, 'operator class',
	           oc.opcname::pg_catalog.text OPERATOR(pg_catalog.||) ' using ' OPERATOR(pg_catalog.||) am.amname::pg_catalog.text
	    FROM pg_catalog.pg_opclass oc
	    JOIN pg_catalog.pg_am am ON am.oid OPERATOR(pg_catalog.=) oc.opcmethod
	    WHERE oc.opcnamespace OPERATOR(pg_catalog.=) (SELECT oid FROM ns)
	    UNION ALL
	    SELECT 'pg_catalog.pg_opfamily'::pg_catalog.regclass, f.oid, 'operator family',
	           f.opfname::pg_catalog.text OPERATOR(pg_catalog.||) ' using ' OPERATOR(pg_catalog.||) am.amname::pg_catalog.text
	    FROM pg_catalog.pg_opfamily f
	    JOIN pg_catalog.pg_am am ON am.oid OPERATOR(pg_catalog.=) f.opfmethod
	    WHERE f.opfnamespace OPERATOR(pg_catalog.=) (SELECT oid FROM ns)
	      AND NOT EXISTS (
	          SELECT 1
	          FROM pg_catalog.pg_opclass oc
	          WHERE oc.opcfamily OPERATOR(pg_catalog.=) f.oid
	            AND oc.opcname OPERATOR(pg_catalog.=) f.opfname
	            AND oc.opcnamespace OPERATOR(pg_catalog.=) f.opfnamespace)
	    UNION ALL
	    SELECT 'pg_catalog.pg_ts_config'::pg_catalog.regclass, cfg.oid, 'text search configuration', cfg.cfgname::pg_catalog.text
	    FROM pg_catalog.pg_ts_config cfg
	    WHERE cfg.cfgnamespace OPERATOR(pg_catalog.=) (SELECT oid FROM ns)
	    UNION ALL
	    SELECT 'pg_catalog.pg_ts_dict'::pg_catalog.regclass, dict.oid, 'text search dictionary', dict.dictname::pg_catalog.text
	    FROM pg_catalog.pg_ts_dict dict
	    WHERE dict.dictnamespace OPERATOR(pg_catalog.=) (SELECT oid FROM ns)
	    UNION ALL
	    SELECT 'pg_catalog.pg_ts_parser'::pg_catalog.regclass, prs.oid, 'text search parser', prs.prsname::pg_catalog.text
	    FROM pg_catalog.pg_ts_parser prs
	    WHERE prs.prsnamespace OPERATOR(pg_catalog.=) (SELECT oid FROM ns)
	    UNION ALL
	    SELECT 'pg_catalog.pg_ts_template'::pg_catalog.regclass, tmpl.oid, 'text search template', tmpl.tmplname::pg_catalog.text
	    FROM pg_catalog.pg_ts_template tmpl
	    WHERE tmpl.tmplnamespace OPERATOR(pg_catalog.=) (SELECT oid FROM ns)
	    UNION ALL
	    SELECT 'pg_catalog.pg_conversion'::pg_catalog.regclass, cv.oid, 'conversion', cv.conname::pg_catalog.text
	    FROM pg_catalog.pg_conversion cv
	    WHERE cv.connamespace OPERATOR(pg_catalog.=) (SELECT oid FROM ns)
	)
	SELECT o.kind, o.name
	FROM objects o
	WHERE NOT EXISTS (
	    SELECT 1
	    FROM pg_catalog.pg_depend e
	    WHERE e.classid OPERATOR(pg_catalog.=) o.classid
	      AND e.objid OPERATOR(pg_catalog.=) o.objid
	      AND e.deptype OPERATOR(pg_catalog.=) ANY (ARRAY['e', 'i']::pg_catalog."char"[])
	      AND NOT (e.refclassid OPERATOR(pg_catalog.=) o.classid
	               AND e.refobjid OPERATOR(pg_catalog.=) o.objid)
	)
	ORDER BY o.kind COLLATE pg_catalog."C", o.name COLLATE pg_catalog."C"`

// ListUnmodeledObjects returns the objects of a live PostgreSQL schema that
// no desired file can declare, sorted by kind and then name, byte for byte
// on every server: sequences no column carries, views, materialized views,
// foreign tables, partitions, domains, standalone composite, range, and base types,
// collations, functions, operators, operator classes and families, text
// search configurations, dictionaries, parsers, and templates, conversions,
// triggers, rules, and extended statistics. A database built from the
// schema's desired files lacks every one of them, so a caller that turns a
// live schema into files (an initial pull) reports them for the owner to
// create some other way, instead of leaving them out in silence. Extension
// members are not listed; they come with their extension. Objects outside
// any schema, such as an event trigger or a publication, are not listed.
//
// Every catalog relation, operator, and type in the query is pg_catalog
// qualified (CO-9), so a search_path that lists a user schema ahead of
// pg_catalog cannot change which objects it finds. The read runs under a
// transaction-local search_path of the listed schema alone, so the type
// names inside a function's or operator's name are the same whatever the
// caller's session path is.
func ListUnmodeledObjects(ctx context.Context, pool *pgxpool.Pool, schema string) ([]UnmodeledObject, error) {
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, fmt.Errorf("begin listing unmodeled objects in schema %q: %w", schema, err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	if _, err := tx.Exec(ctx, dbconn.LocalSearchPath(schema)); err != nil {
		return nil, fmt.Errorf("set the search_path for listing unmodeled objects in schema %q: %w", schema, err)
	}
	rows, err := tx.Query(ctx, listUnmodeledObjectsSQL, schema)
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
