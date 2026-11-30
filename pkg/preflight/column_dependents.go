package preflight

import (
	"cmp"
	"context"
	"fmt"
	"slices"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ColumnDependents names, per column, the objects whose definitions read
// it and that PostgreSQL will not let a type change or a drop of the
// column outlive: views, row-level security policies, triggers, rules,
// publications, generated columns, and partition keys.
type ColumnDependents struct {
	// Views are the views and materialized views that read the column,
	// each rendered "schema"."view".
	Views DependentObjects
	// MaterializedViews names the materialized views among Views and
	// ViewReaders, rendered the same way, sorted, each once. Recreating
	// one runs its query to fill it again, so the manual path names it
	// apart from a plain view.
	MaterializedViews []string
	// ViewReaders maps each view in Views to the views and materialized
	// views that read it, directly or through other views, rendered the
	// same way, each to its longest chain of views from the view: 1 for a
	// view that reads it itself. PostgreSQL refuses to drop a view another
	// view reads, so the readers have to go first, and dropping the deeper
	// ones before the shallower never drops a view another still reads.
	ViewReaders map[string]map[string]int
	// Policies are the row-level security policies whose USING or WITH
	// CHECK expression reads the column, each rendered
	// "policy" ON "schema"."table", the form DROP POLICY takes. A policy
	// counts wherever it is defined: one on another table that reads the
	// column through a subquery blocks the change too.
	Policies DependentObjects
	// Triggers are the triggers whose UPDATE OF list or WHEN condition
	// names the column, each rendered "trigger" ON "schema"."table", the
	// form DROP TRIGGER takes. A trigger whose function reads the column
	// records no dependency on it and does not block the change; it is
	// named in TriggerReads instead.
	Triggers DependentObjects
	// Rules are the rewrite rules whose condition or actions read the
	// column, each rendered "rule" ON "schema"."table", the form DROP RULE
	// takes. A rule counts wherever it is defined: one on another table, or
	// one a view carries beside its query, blocks the change too. A view's
	// own query is its _RETURN rule, which Views names as the view instead.
	Rules DependentObjects
	// TriggerReads are the triggers whose PL/pgSQL function reads the
	// column as NEW.column or OLD.column, each rendered "trigger" ON
	// "schema"."table" (function "schema"."function"() line N). PostgreSQL
	// records no dependency for such a read, so it lets the change run,
	// and the trigger then fails on every row it fires on.
	TriggerReads DependentObjects
	// UncheckedTriggers are the triggers whose function may read the
	// column without the read being visible: a function in a language
	// other than PL/pgSQL, or a PL/pgSQL body that runs dynamic SQL or
	// passes the whole row to an expression. Each is rendered "trigger" ON
	// "schema"."table" (function "schema"."function"() <why>), and every
	// column of the trigger's table names it.
	UncheckedTriggers DependentObjects
	// Publications are the publications whose column list or row filter
	// for the table names the column, each rendered "publication", the
	// form ALTER PUBLICATION takes. A publication that publishes the
	// table without a column list or row filter records no dependency on
	// the column and does not block the change.
	Publications DependentObjects
	// GeneratedColumns are the generated columns whose expression reads
	// the column, each rendered "schema"."table"."column".
	GeneratedColumns DependentObjects
	// PartitionKeys are the partitioned tables whose partition key, as a
	// column or inside an expression, includes the column, each rendered
	// "schema"."table". A key on a partition that is itself partitioned
	// counts on the tables a change reaches.
	PartitionKeys DependentObjects
	// GeneratedColumnCopies maps each generated column of the table to
	// its own copies, rendered as GeneratedColumns renders them, so a
	// drop of the generated column can be matched against the generated
	// columns that read another column.
	GeneratedColumnCopies DependentObjects
}

// DependentObjects names, per column, the dependent objects of one kind
// each reach of a change meets, every identifier quoted, sorted. A column
// no such object reads is absent from every map.
type DependentObjects struct {
	// Tree covers the table and every table below it, partitions and
	// inheritance children alike: what a recursive ALTER COLUMN TYPE
	// changes.
	Tree map[string][]string
	// Drop covers the table and the tables below it whose copy of the
	// column a recursive DROP COLUMN drops: what that drop changes.
	Drop map[string][]string
	// Own covers the table alone: what an ALTER TABLE ONLY changes.
	Own map[string][]string
}

// ReadColumnDependents reads which views, materialized views, policies,
// triggers, rules, publications, generated columns, and partition keys read each column of
// schema.table, and the same-named column of every table below it. A
// column only a table below has is left out: no change to the table
// reaches it.
//
// PostgreSQL refuses to change the type of a column any of them reads,
// even a relabel that rewrites nothing. It refuses to drop one without
// CASCADE, and refuses to drop a partition key column at all. A recursive type change reaches the column on every
// table below, so a dependent on any of them blocks it. A recursive drop
// reaches less: a child loses its copy only when it does not declare the
// column itself and every parent it inherits the column from loses its
// copy in the same drop. A child that declared the column, merged it on
// INHERIT, or also inherits it from a parent outside the drop keeps its
// copy and its dependents, while one that inherits it along two paths
// from the dropped table loses it. Partitions never declare a column of
// their own, so a drop reaches every partition. The dependency is the one
// pg_depend records to the column: from the view's rewrite rule, the
// policy, the trigger, the rule, the publication's entry for the table,
// or the generated column (from its expression on PostgreSQL 15 and
// later, from the generated column itself before that),
// and from the column to its own table for a partition key column. A
// trigger a partition clones from a parent's trigger in the tree is named
// once, as the parent's: PostgreSQL drops the clones with it and refuses
// to drop one alone. A view that reads
// the table without naming the column does not appear. The read is a planning fact: the server's own refusal
// at execution stays the backstop for a dependent created after it.
func ReadColumnDependents(ctx context.Context, pool *pgxpool.Pool, schema, table string) (ColumnDependents, error) {
	name := pgx.Identifier{schema, table}.Sanitize()
	tables, root, materialized, err := readDependentTree(ctx, pool, schema, table)
	if err != nil {
		return ColumnDependents{}, fmt.Errorf("read the objects that depend on the columns of %s: %w", name, err)
	}
	readers, readerMaterialized, err := readViewReaders(ctx, pool, tables)
	if err != nil {
		return ColumnDependents{}, fmt.Errorf("read the views that read the views on %s: %w", name, err)
	}
	materialized = slices.Compact(slices.Sorted(slices.Values(append(materialized, readerMaterialized...))))
	if err := addTriggerReads(ctx, pool, tables); err != nil {
		return ColumnDependents{}, fmt.Errorf("read the trigger functions on %s: %w", name, err)
	}
	deps := ColumnDependents{
		MaterializedViews:     materialized,
		ViewReaders:           readers,
		Views:                 newDependentObjects(),
		Policies:              newDependentObjects(),
		Triggers:              newDependentObjects(),
		Rules:                 newDependentObjects(),
		TriggerReads:          newDependentObjects(),
		UncheckedTriggers:     newDependentObjects(),
		Publications:          newDependentObjects(),
		GeneratedColumns:      newDependentObjects(),
		PartitionKeys:         newDependentObjects(),
		GeneratedColumnCopies: newDependentObjects(),
	}
	rootTable, ok := tables[root]
	if !ok {
		return deps, nil
	}
	children := map[uint32][]uint32{}
	for oid, t := range tables {
		for _, parent := range t.parents {
			if _, inTree := tables[parent]; inTree {
				children[parent] = append(children[parent], oid)
			}
		}
	}
	byKind := map[string]DependentObjects{
		dependentView:         deps.Views,
		dependentPolicy:       deps.Policies,
		dependentTrigger:      deps.Triggers,
		dependentRule:         deps.Rules,
		dependentTriggerRead:  deps.TriggerReads,
		dependentUnchecked:    deps.UncheckedTriggers,
		dependentPublication:  deps.Publications,
		dependentGenerated:    deps.GeneratedColumns,
		dependentPartitionKey: deps.PartitionKeys,
	}
	for column := range rootTable.columns {
		dropped := droppedCopies(root, column, tables, children)
		tree, drop := map[string][]dependentName{}, map[string][]dependentName{}
		for oid, t := range tables {
			c, ok := t.columns[column]
			if !ok {
				continue
			}
			for _, d := range c.dependents {
				tree[d.kind] = append(tree[d.kind], d)
				if dropped[oid] {
					drop[d.kind] = append(drop[d.kind], d)
				}
			}
		}
		own := map[string][]dependentName{}
		for _, d := range rootTable.columns[column].dependents {
			own[d.kind] = append(own[d.kind], d)
		}
		for kind, into := range byKind {
			setDependents(into.Tree, column, tree[kind])
			setDependents(into.Drop, column, drop[kind])
			setDependents(into.Own, column, own[kind])
		}
		if rootTable.columns[column].generated {
			setGeneratedCopies(deps.GeneratedColumnCopies, column, tables, root, dropped)
		}
	}
	return deps, nil
}

// setGeneratedCopies records the copies of the generated column column:
// every table's copy for the tree, the copies a recursive drop removes
// for a drop, and the table's own copy for ONLY.
func setGeneratedCopies(into DependentObjects, column string, tables map[uint32]*dependentTable, root uint32, dropped map[uint32]bool) {
	var tree, drop []dependentName
	for oid, t := range tables {
		if _, ok := t.columns[column]; !ok {
			continue
		}
		copied := dependentName{kind: dependentGenerated, schema: t.schema, relation: t.relation, member: column}
		tree = append(tree, copied)
		if dropped[oid] {
			drop = append(drop, copied)
		}
	}
	rootTable := tables[root]
	setDependents(into.Tree, column, tree)
	setDependents(into.Drop, column, drop)
	setDependents(into.Own, column, []dependentName{{kind: dependentGenerated, schema: rootTable.schema, relation: rootTable.relation, member: column}})
}

func newDependentObjects() DependentObjects {
	return DependentObjects{Tree: map[string][]string{}, Drop: map[string][]string{}, Own: map[string][]string{}}
}

// dependentTable is one table at or below the table ReadColumnDependents
// reads.
type dependentTable struct {
	schema, relation string
	// parents are the tables this one inherits from, inside the tree or
	// not.
	parents []uint32
	columns map[string]*dependentColumn
}

// dependentColumn is a table's copy of a column and the objects that
// read it.
type dependentColumn struct {
	local      bool
	inhcount   int32
	generated  bool
	dependents []dependentName
}

// dependentName names one dependent of a kind: a view or a partitioned
// table by relation alone, a policy or a trigger by member and the table
// it is defined on, a publication by member alone, and a generated column
// by member and its table. A trigger whose function reads the column also
// carries the function and the detail its rendering ends with: the body
// lines that read the column, or why the body cannot be checked.
type dependentName struct{ kind, schema, relation, member, function, detail string }

// The kinds of dependent readDependentTree reports.
const (
	dependentView = "view"
	// dependentMaterializedView is read as a view, and its name is kept
	// in ColumnDependents.MaterializedViews.
	dependentMaterializedView = "materialized-view"
	dependentPolicy           = "policy"
	dependentTrigger          = "trigger"
	dependentRule             = "rule"
	dependentTriggerRead      = "trigger-read"
	dependentUnchecked        = "unchecked-trigger"
	dependentPublication      = "publication"
	dependentGenerated        = "generated"
	dependentPartitionKey     = "partition-key"
)

// readDependentTree reads schema.table and every table below it, each
// with its name, its parents, its live columns' inheritance counts and
// whether each is generated, and the objects that read each column, in one statement so the facts come from one
// snapshot. root is the table's oid; a table that does not exist
// yields no tables. materialized names, rendered and sorted, the
// dependent views that are materialized views.
func readDependentTree(ctx context.Context, pool *pgxpool.Pool, schema, table string) (tables map[uint32]*dependentTable, root uint32, materialized []string, err error) {
	// INV: CO-9 — every relation, function, and operator is
	// pg_catalog-qualified.
	rows, err := pool.Query(ctx, `WITH RECURSIVE root(oid) AS (
			SELECT pg_catalog.to_regclass(pg_catalog.quote_ident($1) OPERATOR(pg_catalog.||) '.'
				OPERATOR(pg_catalog.||) pg_catalog.quote_ident($2))::pg_catalog.oid
		),
		tree(oid) AS (
			SELECT oid FROM root
			UNION
			SELECT i.inhrelid
			FROM tree
			JOIN pg_catalog.pg_inherits i ON i.inhparent OPERATOR(pg_catalog.=) tree.oid
		)
		SELECT tree.oid, tree.oid OPERATOR(pg_catalog.=) (SELECT oid FROM root),
			tn.nspname::pg_catalog.text, tc.relname::pg_catalog.text,
			ARRAY(SELECT i.inhparent FROM pg_catalog.pg_inherits i
				WHERE i.inhrelid OPERATOR(pg_catalog.=) tree.oid),
			a.attname::pg_catalog.text, a.attislocal, a.attinhcount::pg_catalog.int4,
			a.attgenerated OPERATOR(pg_catalog.<>) '',
			deps.kind, deps.nspname::pg_catalog.text, deps.relname::pg_catalog.text,
			deps.member::pg_catalog.text
		FROM tree
		JOIN pg_catalog.pg_class tc ON tc.oid OPERATOR(pg_catalog.=) tree.oid
		JOIN pg_catalog.pg_namespace tn ON tn.oid OPERATOR(pg_catalog.=) tc.relnamespace
		JOIN pg_catalog.pg_attribute a ON a.attrelid OPERATOR(pg_catalog.=) tree.oid
			AND a.attnum OPERATOR(pg_catalog.>) 0 AND NOT a.attisdropped
		LEFT JOIN LATERAL (
			SELECT CASE WHEN v.relkind OPERATOR(pg_catalog.=) 'm' THEN 'materialized-view' ELSE 'view' END::pg_catalog.text AS kind,
				n.nspname, v.relname,
				NULL::pg_catalog.name AS member
			FROM pg_catalog.pg_depend d
			JOIN pg_catalog.pg_rewrite r ON r.oid OPERATOR(pg_catalog.=) d.objid
			JOIN pg_catalog.pg_class v ON v.oid OPERATOR(pg_catalog.=) r.ev_class
			JOIN pg_catalog.pg_namespace n ON n.oid OPERATOR(pg_catalog.=) v.relnamespace
			WHERE d.classid OPERATOR(pg_catalog.=) 'pg_catalog.pg_rewrite'::pg_catalog.regclass
			  AND d.refclassid OPERATOR(pg_catalog.=) 'pg_catalog.pg_class'::pg_catalog.regclass
			  AND d.refobjid OPERATOR(pg_catalog.=) tree.oid
			  AND d.refobjsubid OPERATOR(pg_catalog.=) a.attnum
			  AND v.oid OPERATOR(pg_catalog.<>) tree.oid
			  AND v.relkind OPERATOR(pg_catalog.=) ANY ('{v,m}'::pg_catalog."char"[])
			  AND r.rulename OPERATOR(pg_catalog.=) '_RETURN'
			UNION
			SELECT 'policy'::pg_catalog.text, n.nspname, c.relname, p.polname
			FROM pg_catalog.pg_depend d
			JOIN pg_catalog.pg_policy p ON p.oid OPERATOR(pg_catalog.=) d.objid
			JOIN pg_catalog.pg_class c ON c.oid OPERATOR(pg_catalog.=) p.polrelid
			JOIN pg_catalog.pg_namespace n ON n.oid OPERATOR(pg_catalog.=) c.relnamespace
			WHERE d.classid OPERATOR(pg_catalog.=) 'pg_catalog.pg_policy'::pg_catalog.regclass
			  AND d.refclassid OPERATOR(pg_catalog.=) 'pg_catalog.pg_class'::pg_catalog.regclass
			  AND d.refobjid OPERATOR(pg_catalog.=) tree.oid
			  AND d.refobjsubid OPERATOR(pg_catalog.=) a.attnum
			UNION
			SELECT 'trigger'::pg_catalog.text, n.nspname, c.relname, tg.tgname
			FROM pg_catalog.pg_depend d
			JOIN pg_catalog.pg_trigger tg ON tg.oid OPERATOR(pg_catalog.=) d.objid
			JOIN pg_catalog.pg_class c ON c.oid OPERATOR(pg_catalog.=) tg.tgrelid
			JOIN pg_catalog.pg_namespace n ON n.oid OPERATOR(pg_catalog.=) c.relnamespace
			WHERE d.classid OPERATOR(pg_catalog.=) 'pg_catalog.pg_trigger'::pg_catalog.regclass
			  AND d.refclassid OPERATOR(pg_catalog.=) 'pg_catalog.pg_class'::pg_catalog.regclass
			  AND d.refobjid OPERATOR(pg_catalog.=) tree.oid
			  AND d.refobjsubid OPERATOR(pg_catalog.=) a.attnum
			  AND NOT EXISTS (
				SELECT FROM pg_catalog.pg_trigger pt
				JOIN tree parent ON parent.oid OPERATOR(pg_catalog.=) pt.tgrelid
				WHERE pt.oid OPERATOR(pg_catalog.=) tg.tgparentid
			  )
			UNION
			SELECT 'rule'::pg_catalog.text, n.nspname, c.relname, r.rulename
			FROM pg_catalog.pg_depend d
			JOIN pg_catalog.pg_rewrite r ON r.oid OPERATOR(pg_catalog.=) d.objid
			JOIN pg_catalog.pg_class c ON c.oid OPERATOR(pg_catalog.=) r.ev_class
			JOIN pg_catalog.pg_namespace n ON n.oid OPERATOR(pg_catalog.=) c.relnamespace
			WHERE d.classid OPERATOR(pg_catalog.=) 'pg_catalog.pg_rewrite'::pg_catalog.regclass
			  AND d.refclassid OPERATOR(pg_catalog.=) 'pg_catalog.pg_class'::pg_catalog.regclass
			  AND d.refobjid OPERATOR(pg_catalog.=) tree.oid
			  AND d.refobjsubid OPERATOR(pg_catalog.=) a.attnum
			  AND (c.relkind OPERATOR(pg_catalog.<>) ALL ('{v,m}'::pg_catalog."char"[])
			       OR r.rulename OPERATOR(pg_catalog.<>) '_RETURN')
			UNION
			SELECT 'publication'::pg_catalog.text, '', '', pub.pubname
			FROM pg_catalog.pg_depend d
			JOIN pg_catalog.pg_publication_rel pr ON pr.oid OPERATOR(pg_catalog.=) d.objid
			JOIN pg_catalog.pg_publication pub ON pub.oid OPERATOR(pg_catalog.=) pr.prpubid
			WHERE d.classid OPERATOR(pg_catalog.=) 'pg_catalog.pg_publication_rel'::pg_catalog.regclass
			  AND d.refclassid OPERATOR(pg_catalog.=) 'pg_catalog.pg_class'::pg_catalog.regclass
			  AND d.refobjid OPERATOR(pg_catalog.=) tree.oid
			  AND d.refobjsubid OPERATOR(pg_catalog.=) a.attnum
			UNION
			SELECT 'generated'::pg_catalog.text, n.nspname, c.relname, g.attname
			FROM pg_catalog.pg_depend d
			JOIN pg_catalog.pg_attrdef ad ON ad.oid OPERATOR(pg_catalog.=) d.objid
			JOIN pg_catalog.pg_attribute g
			  ON g.attrelid OPERATOR(pg_catalog.=) ad.adrelid AND g.attnum OPERATOR(pg_catalog.=) ad.adnum
			JOIN pg_catalog.pg_class c ON c.oid OPERATOR(pg_catalog.=) ad.adrelid
			JOIN pg_catalog.pg_namespace n ON n.oid OPERATOR(pg_catalog.=) c.relnamespace
			WHERE d.classid OPERATOR(pg_catalog.=) 'pg_catalog.pg_attrdef'::pg_catalog.regclass
			  AND d.refclassid OPERATOR(pg_catalog.=) 'pg_catalog.pg_class'::pg_catalog.regclass
			  AND d.refobjid OPERATOR(pg_catalog.=) tree.oid
			  AND d.refobjsubid OPERATOR(pg_catalog.=) a.attnum
			  AND ad.adnum OPERATOR(pg_catalog.<>) a.attnum
			  AND g.attgenerated OPERATOR(pg_catalog.<>) ''
			UNION
			SELECT 'generated'::pg_catalog.text, n.nspname, c.relname, g.attname
			FROM pg_catalog.pg_depend d
			JOIN pg_catalog.pg_attribute g
			  ON g.attrelid OPERATOR(pg_catalog.=) d.objid AND g.attnum OPERATOR(pg_catalog.=) d.objsubid
			JOIN pg_catalog.pg_class c ON c.oid OPERATOR(pg_catalog.=) d.objid
			JOIN pg_catalog.pg_namespace n ON n.oid OPERATOR(pg_catalog.=) c.relnamespace
			WHERE d.classid OPERATOR(pg_catalog.=) 'pg_catalog.pg_class'::pg_catalog.regclass
			  AND d.objid OPERATOR(pg_catalog.=) tree.oid
			  AND d.objsubid OPERATOR(pg_catalog.<>) a.attnum
			  AND d.refclassid OPERATOR(pg_catalog.=) 'pg_catalog.pg_class'::pg_catalog.regclass
			  AND d.refobjid OPERATOR(pg_catalog.=) tree.oid
			  AND d.refobjsubid OPERATOR(pg_catalog.=) a.attnum
			  AND d.deptype OPERATOR(pg_catalog.=) 'a'
			  AND g.attgenerated OPERATOR(pg_catalog.<>) ''
			UNION
			SELECT 'partition-key'::pg_catalog.text, n.nspname, c.relname, NULL::pg_catalog.name
			FROM pg_catalog.pg_depend d
			JOIN pg_catalog.pg_class c ON c.oid OPERATOR(pg_catalog.=) d.objid
			JOIN pg_catalog.pg_namespace n ON n.oid OPERATOR(pg_catalog.=) c.relnamespace
			WHERE d.classid OPERATOR(pg_catalog.=) 'pg_catalog.pg_class'::pg_catalog.regclass
			  AND d.objid OPERATOR(pg_catalog.=) tree.oid
			  AND d.objsubid OPERATOR(pg_catalog.=) a.attnum
			  AND d.refclassid OPERATOR(pg_catalog.=) 'pg_catalog.pg_class'::pg_catalog.regclass
			  AND d.refobjid OPERATOR(pg_catalog.=) tree.oid
			  AND d.refobjsubid OPERATOR(pg_catalog.=) 0
			  AND d.deptype OPERATOR(pg_catalog.=) 'i'
			  AND c.relkind OPERATOR(pg_catalog.=) 'p'
		) deps ON true`, schema, table)
	if err != nil {
		return nil, 0, nil, err
	}
	defer rows.Close()
	tables = map[uint32]*dependentTable{}
	for rows.Next() {
		var oid uint32
		var isRoot bool
		var tableSchema, relation string
		var parents []uint32
		var column string
		var c dependentColumn
		var kind, depSchema, depRelation, member *string
		if err := rows.Scan(&oid, &isRoot, &tableSchema, &relation, &parents, &column, &c.local, &c.inhcount, &c.generated,
			&kind, &depSchema, &depRelation, &member); err != nil {
			return nil, 0, nil, err
		}
		if isRoot {
			root = oid
		}
		t, ok := tables[oid]
		if !ok {
			t = &dependentTable{schema: tableSchema, relation: relation, parents: parents, columns: map[string]*dependentColumn{}}
			tables[oid] = t
		}
		existing, ok := t.columns[column]
		if !ok {
			existing = &c
			t.columns[column] = existing
		}
		if kind == nil {
			continue
		}
		d := dependentName{kind: *kind, schema: *depSchema, relation: *depRelation}
		switch *kind {
		case dependentMaterializedView:
			d.kind = dependentView
			materialized = append(materialized, d.render())
		case dependentView, dependentPartitionKey:
		case dependentPolicy, dependentTrigger, dependentRule, dependentGenerated:
			d.member = *member
		case dependentPublication:
			// A publication is a database object, not a table's: one that
			// lists the column on two tables of the tree is named once.
			d = dependentName{kind: *kind, member: *member}
		default:
			return nil, 0, nil, fmt.Errorf("column %s of table %d has a dependent of unknown kind %q", column, oid, *kind)
		}
		existing.dependents = append(existing.dependents, d)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, nil, err
	}
	slices.Sort(materialized)
	return tables, root, slices.Compact(materialized), nil
}

// maxViewDepth bounds the walk over views that read views. PostgreSQL
// records no cycle among views, so the bound only keeps a catalog it does
// not expect from walking forever.
const maxViewDepth = 64

// readViewReaders reads, for each view that reads a column in tables, the
// views and materialized views that read it, directly or through other
// views, each with its longest distance from the view. It also names the
// readers that are materialized views.
func readViewReaders(ctx context.Context, pool *pgxpool.Pool, tables map[uint32]*dependentTable) (map[string]map[string]int, []string, error) {
	var schemas, relations []string
	for _, t := range tables {
		for _, c := range t.columns {
			for _, d := range c.dependents {
				if d.kind == dependentView {
					schemas, relations = append(schemas, d.schema), append(relations, d.relation)
				}
			}
		}
	}
	if len(schemas) == 0 {
		return nil, nil, nil
	}
	// INV: CO-9 — every relation, function, and operator is
	// pg_catalog-qualified.
	rows, err := pool.Query(ctx, `WITH RECURSIVE roots(oid) AS (
			SELECT DISTINCT v.oid
			FROM ROWS FROM (pg_catalog.unnest($1::pg_catalog.text[]), pg_catalog.unnest($2::pg_catalog.text[])) AS r(nspname, relname)
			JOIN pg_catalog.pg_namespace n ON n.nspname OPERATOR(pg_catalog.=) r.nspname
			JOIN pg_catalog.pg_class v ON v.relnamespace OPERATOR(pg_catalog.=) n.oid
				AND v.relname OPERATOR(pg_catalog.=) r.relname
		),
		walk(root, oid, depth) AS (
			SELECT oid, oid, 0 FROM roots
			UNION
			SELECT walk.root, rv.oid, walk.depth OPERATOR(pg_catalog.+) 1
			FROM walk
			JOIN pg_catalog.pg_depend d ON d.refobjid OPERATOR(pg_catalog.=) walk.oid
				AND d.refclassid OPERATOR(pg_catalog.=) 'pg_catalog.pg_class'::pg_catalog.regclass
				AND d.classid OPERATOR(pg_catalog.=) 'pg_catalog.pg_rewrite'::pg_catalog.regclass
			JOIN pg_catalog.pg_rewrite r ON r.oid OPERATOR(pg_catalog.=) d.objid
			JOIN pg_catalog.pg_class rv ON rv.oid OPERATOR(pg_catalog.=) r.ev_class
			WHERE rv.oid OPERATOR(pg_catalog.<>) walk.oid
			  AND rv.relkind OPERATOR(pg_catalog.=) ANY ('{v,m}'::pg_catalog."char"[])
			  AND walk.depth OPERATOR(pg_catalog.<) $3
		)
		SELECT rn.nspname::pg_catalog.text, rc.relname::pg_catalog.text,
			n.nspname::pg_catalog.text, c.relname::pg_catalog.text,
			c.relkind OPERATOR(pg_catalog.=) 'm', pg_catalog.max(walk.depth)::pg_catalog.int4
		FROM walk
		JOIN pg_catalog.pg_class rc ON rc.oid OPERATOR(pg_catalog.=) walk.root
		JOIN pg_catalog.pg_namespace rn ON rn.oid OPERATOR(pg_catalog.=) rc.relnamespace
		JOIN pg_catalog.pg_class c ON c.oid OPERATOR(pg_catalog.=) walk.oid
		JOIN pg_catalog.pg_namespace n ON n.oid OPERATOR(pg_catalog.=) c.relnamespace
		WHERE walk.depth OPERATOR(pg_catalog.>) 0
		GROUP BY rn.nspname, rc.relname, n.nspname, c.relname, c.relkind`, schemas, relations, maxViewDepth)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	readers := map[string]map[string]int{}
	var materialized []string
	for rows.Next() {
		var rootSchema, rootRelation, schema, relation string
		var isMaterialized bool
		var depth int32
		if err := rows.Scan(&rootSchema, &rootRelation, &schema, &relation, &isMaterialized, &depth); err != nil {
			return nil, nil, err
		}
		root := dependentName{kind: dependentView, schema: rootSchema, relation: rootRelation}.render()
		reader := dependentName{kind: dependentView, schema: schema, relation: relation}.render()
		if readers[root] == nil {
			readers[root] = map[string]int{}
		}
		readers[root][reader] = int(depth)
		if isMaterialized {
			materialized = append(materialized, reader)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	return readers, materialized, nil
}

// droppedCopies returns the tables whose copy of column a recursive DROP
// COLUMN on root drops, root included. It replays the server's walk: each
// dropped table visits its children, and a child's copy goes when the
// child does not declare the column and this visit is the last of the
// parents it inherits the column from; otherwise the visit only lowers the
// child's inheritance count, and the copy survives.
func droppedCopies(root uint32, column string, tables map[uint32]*dependentTable, children map[uint32][]uint32) map[uint32]bool {
	dropped := map[uint32]bool{root: true}
	remaining := map[uint32]int32{}
	var visit func(parent uint32)
	visit = func(parent uint32) {
		for _, child := range children[parent] {
			c, ok := tables[child].columns[column]
			if !ok || dropped[child] {
				continue
			}
			if _, seen := remaining[child]; !seen {
				remaining[child] = c.inhcount
			}
			if remaining[child] == 1 && !c.local {
				dropped[child] = true
				visit(child)
				continue
			}
			remaining[child]--
		}
	}
	visit(root)
	return dropped
}

// setDependents records dependents of one kind under column, deduplicated
// and sorted by schema, then relation, then member name, bytewise, each
// rendered with every identifier quoted (dependentName.render). No
// dependents leaves column absent.
func setDependents(into map[string][]string, column string, deps []dependentName) {
	if len(deps) == 0 {
		return
	}
	sorted := slices.SortedFunc(slices.Values(deps), func(a, b dependentName) int {
		return cmp.Or(cmp.Compare(a.schema, b.schema), cmp.Compare(a.relation, b.relation), cmp.Compare(a.member, b.member),
			cmp.Compare(a.function, b.function), cmp.Compare(a.detail, b.detail))
	})
	sorted = slices.Compact(sorted)
	out := make([]string, len(sorted))
	for i, d := range sorted {
		out[i] = d.render()
	}
	into[column] = out
}

// render quotes every identifier of the name: "schema"."view" for a view
// and "schema"."table" for a partitioned table, "policy" ON
// "schema"."table" for a policy and "trigger" ON "schema"."table" for a
// trigger, the forms their DROP statements take, "publication" for a
// publication, the form ALTER PUBLICATION takes, and
// "schema"."table"."column" for a generated column. A trigger whose
// function reads the column is the trigger followed by its function and
// the detail in parentheses.
func (d dependentName) render() string {
	switch d.kind {
	case dependentTriggerRead, dependentUnchecked:
		detail := "function " + d.function
		if d.detail != "" {
			detail += " " + d.detail
		}
		return pgx.Identifier{d.member}.Sanitize() + " ON " + pgx.Identifier{d.schema, d.relation}.Sanitize() + " (" + detail + ")"
	case dependentPolicy, dependentTrigger, dependentRule:
		return pgx.Identifier{d.member}.Sanitize() + " ON " + pgx.Identifier{d.schema, d.relation}.Sanitize()
	case dependentGenerated:
		return pgx.Identifier{d.schema, d.relation, d.member}.Sanitize()
	case dependentPublication:
		return pgx.Identifier{d.member}.Sanitize()
	default:
		return pgx.Identifier{d.schema, d.relation}.Sanitize()
	}
}
