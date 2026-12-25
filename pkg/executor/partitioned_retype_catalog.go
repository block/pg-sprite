package executor

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/block/pg-sprite/pkg/statement"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// The catalog reads of the online retype of a partitioned table's column:
// the partitioned indexes a retype rebuilds, each one's tree of attached
// indexes with what the swap carries across, and the storage of every index
// on the tree, which the swap checks the statement kept.

// retypeIndexNode is one index of a partitioned index's tree: the
// partitioned index itself, a sub-partitioned partition's index attached
// under it, or a leaf partition's index.
type retypeIndexNode struct {
	oid       uint32
	schema    string
	name      string
	relkind   string
	def       string
	parentOID uint32
	tableOID  uint32
	table     string
	// quotedComment is the index's comment as a literal the server quoted,
	// or empty when it has none.
	quotedComment string
	// The properties the swap cannot carry from an index to the one that
	// replaces it.
	tablespace      uint32
	reloptions      []string
	replicaIdentity bool
	clustered       bool
	backsConstraint bool
	expression      bool
	valid           bool
}

func (n retypeIndexNode) qualified() string { return qualifiedName(n.schema, n.name) }

func (n retypeIndexNode) quoted() string { return pgx.Identifier{n.schema, n.name}.Sanitize() }

// retypeIndexTree is a partitioned index's tree, the partitioned index
// first and every index before those attached under it.
type retypeIndexTree []retypeIndexNode

func (t retypeIndexTree) root() retypeIndexNode { return t[0] }

// leaves maps each leaf partition's OID to its index.
func (t retypeIndexTree) leaves() map[uint32]retypeIndexNode {
	leaves := map[uint32]retypeIndexNode{}
	for _, n := range t {
		if n.relkind == "i" {
			leaves[n.tableOID] = n
		}
	}
	return leaves
}

// requireCarriable refuses, with ErrRetypeIndexShape, a tree whose
// partitioned index is invalid, and a tree with an index whose role or
// setting the swap's replacement would not have: a replica identity or
// clustering index, an index in a tablespace of its own, one with storage
// parameters other than the partitioned index's, one that backs a
// constraint, and one with an expression or a predicate, which ALTER COLUMN
// TYPE rebuilds even where it relabels a plain key index. Only an
// expression column can carry an index statistics target, so this also
// refuses one. The run checks every tree before it builds the first copy,
// and the swap checks again after the copies are built, so a setting that
// appears during the build is refused with the copies in place; either
// way the column and the indexes are unchanged.
func (t retypeIndexTree) requireCarriable() error {
	root := t.root()
	for _, n := range t {
		var why string
		switch {
		case n.oid == root.oid && !n.valid:
			why = "is invalid, so a partition has no index attached under it"
		case n.replicaIdentity:
			why = "is the replica identity index of " + n.table
		case n.clustered:
			why = "is the index " + n.table + " is clustered on"
		case n.tablespace != 0:
			why = "is in a tablespace of its own"
		case !slices.Equal(n.reloptions, root.reloptions):
			why = "has storage parameters other than " + root.qualified() + "'s"
		case n.backsConstraint:
			why = "backs a constraint"
		case n.expression:
			why = "has an expression or a predicate, so the retype rebuilds it on every table"
		default:
			continue
		}
		return fmt.Errorf("%w: %s %s, which the index that replaces it would not carry", ErrRetypeIndexShape, n.qualified(), why)
	}
	return nil
}

// retypeTableOIDSQL finds the table by name.
const retypeTableOIDSQL = `SELECT c.oid
		   FROM pg_catalog.pg_class c
		   JOIN pg_catalog.pg_namespace n ON n.oid OPERATOR(pg_catalog.=) c.relnamespace
		  WHERE n.nspname OPERATOR(pg_catalog.=) $1 AND c.relname OPERATOR(pg_catalog.=) $2
		    AND c.relkind OPERATOR(pg_catalog.=) 'p'`

// retypeTableOID reads the OID of the partitioned table schema.table.
func retypeTableOID(ctx context.Context, q querier, schema, table string) (uint32, error) {
	var oid uint32
	if err := q.QueryRow(ctx, retypeTableOIDSQL, schema, table).Scan(&oid); err != nil {
		return 0, fmt.Errorf("read the partitioned table %s: %w", qualifiedName(schema, table), err)
	}
	return oid, nil
}

// carriableRetypeTrees reads the partitioned table st alters and the tree of
// every partitioned index a retype of columns rebuilds, and refuses, with
// ErrRetypeIndexShape, a tree the swap cannot carry across and a partition
// index the retype would rebuild (requireNoRebuiltPartitionIndex). A refusal
// still returns the table and the trees it read, so the retype can name the
// copies an earlier run left on them.
func carriableRetypeTrees(ctx context.Context, pool *pgxpool.Pool, st statement.Statement, columns []string) (uint32, []retypeIndexTree, error) {
	var (
		tableOID uint32
		indexes  []retypeIndexTree
		rebuilt  []rebuiltPartitionIndex
	)
	err := briefTx{pool: pool}.read(ctx, "read the partitioned indexes "+st.SQL()+" rebuilds", func(ctx context.Context, q querier) error {
		var err error
		if tableOID, err = retypeTableOID(ctx, q, st.Schema(), st.Table()); err != nil {
			return err
		}
		if indexes, err = readRetypeIndexTrees(ctx, q, tableOID, columns); err != nil {
			return err
		}
		rebuilt, err = readRebuiltPartitionIndexes(ctx, q, tableOID, columns)
		return err
	})
	if err != nil {
		return 0, nil, err
	}
	if len(indexes) == 0 {
		return 0, nil, fmt.Errorf("%w: no partitioned index under %s reads a retyped column", ErrRetypeTreeChanged, qualifiedName(st.Schema(), st.Table()))
	}
	for _, idx := range indexes {
		if err := idx.requireCarriable(); err != nil {
			return tableOID, indexes, err
		}
	}
	return tableOID, indexes, refuseRebuiltPartitionIndex(rebuilt, columns)
}

// retypeIndexRootsSQL selects, in name order, every partitioned index on the
// table $1 or a partitioned table below it, attached to no index above it,
// that reads one of the columns named in $2 as a key or in an expression or
// predicate: the indexes a retype of those columns rebuilds. An index
// attached under one of them is that one's to carry. A dropped column needs
// no filter, for two reasons: dropping a column drops every index that reads
// it, so no index's key or dependency names a dropped column, and the server
// renames a dropped column's attname, so the name match never finds it.
const retypeIndexRootsSQL = `
		WITH RECURSIVE tree(relid) AS (
			SELECT $1::pg_catalog.oid
			UNION
			SELECT i.inhrelid
			FROM pg_catalog.pg_inherits i
			JOIN tree t ON i.inhparent OPERATOR(pg_catalog.=) t.relid
			JOIN pg_catalog.pg_class c ON c.oid OPERATOR(pg_catalog.=) i.inhrelid
			WHERE c.relkind OPERATOR(pg_catalog.=) 'p'
		)
		SELECT DISTINCT x.indexrelid, ns.nspname, ic.relname
		FROM tree t
		JOIN pg_catalog.pg_index x ON x.indrelid OPERATOR(pg_catalog.=) t.relid
		JOIN pg_catalog.pg_class ic ON ic.oid OPERATOR(pg_catalog.=) x.indexrelid
		JOIN pg_catalog.pg_namespace ns ON ns.oid OPERATOR(pg_catalog.=) ic.relnamespace
		JOIN pg_catalog.pg_attribute a
		  ON a.attrelid OPERATOR(pg_catalog.=) t.relid
		 AND a.attnum OPERATOR(pg_catalog.>) 0
		 AND a.attname OPERATOR(pg_catalog.=) ANY ($2::pg_catalog.text[])
		WHERE ic.relkind OPERATOR(pg_catalog.=) 'I'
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
		ORDER BY ic.relname, x.indexrelid`

// retypeIndexTreeSQL selects the tree of the partitioned index $1, parents
// before the indexes attached under them, with what the swap reads of each.
const retypeIndexTreeSQL = `
		WITH RECURSIVE tree(oid, parent, depth) AS (
			SELECT $1::pg_catalog.oid, 0::pg_catalog.oid, 0
			UNION ALL
			SELECT h.inhrelid, h.inhparent, t.depth OPERATOR(pg_catalog.+) 1
			FROM pg_catalog.pg_inherits h
			JOIN tree t ON h.inhparent OPERATOR(pg_catalog.=) t.oid
		)
		SELECT c.oid, n.nspname, c.relname, c.relkind::pg_catalog.text,
		       pg_catalog.pg_get_indexdef(c.oid), t.parent, x.indrelid, tc.relname,
		       COALESCE(pg_catalog.quote_literal(pg_catalog.obj_description(c.oid, 'pg_class')), ''),
		       c.reltablespace, COALESCE(c.reloptions, '{}'::pg_catalog.text[]),
		       x.indisreplident, x.indisclustered,
		       EXISTS (SELECT FROM pg_catalog.pg_constraint k WHERE k.conindid OPERATOR(pg_catalog.=) c.oid),
		       (x.indexprs IS NOT NULL OR x.indpred IS NOT NULL),
		       x.indisvalid
		FROM tree t
		JOIN pg_catalog.pg_class c ON c.oid OPERATOR(pg_catalog.=) t.oid
		JOIN pg_catalog.pg_namespace n ON n.oid OPERATOR(pg_catalog.=) c.relnamespace
		JOIN pg_catalog.pg_index x ON x.indexrelid OPERATOR(pg_catalog.=) c.oid
		JOIN pg_catalog.pg_class tc ON tc.oid OPERATOR(pg_catalog.=) x.indrelid
		ORDER BY t.depth, c.oid`

// readRetypeIndexTrees reads the tree of every partitioned index a retype
// of columns on the table tableOID rebuilds, in the roots' name order. It
// must run under catalogReadPath, which prints each definition fully
// qualified.
func readRetypeIndexTrees(ctx context.Context, q querier, tableOID uint32, columns []string) ([]retypeIndexTree, error) {
	rows, err := q.Query(ctx, retypeIndexRootsSQL, tableOID, columns)
	if err != nil {
		return nil, fmt.Errorf("list the partitioned indexes reading %s: %w", strings.Join(columns, ", "), err)
	}
	var root retypeIndexNode
	var roots []retypeIndexNode
	if _, err := pgx.ForEachRow(rows, []any{&root.oid, &root.schema, &root.name}, func() error {
		roots = append(roots, root)
		return nil
	}); err != nil {
		return nil, fmt.Errorf("list the partitioned indexes reading %s: %w", strings.Join(columns, ", "), err)
	}
	trees := make([]retypeIndexTree, 0, len(roots))
	for _, root := range roots {
		tree, err := readRetypeIndexTree(ctx, q, root)
		if err != nil {
			return nil, err
		}
		trees = append(trees, tree)
	}
	return trees, nil
}

// readRetypeIndexTree reads the tree of the partitioned index root, which
// names it by its OID, schema, and name as the run listed it.
func readRetypeIndexTree(ctx context.Context, q querier, root retypeIndexNode) (retypeIndexTree, error) {
	rows, err := q.Query(ctx, retypeIndexTreeSQL, root.oid)
	if err != nil {
		return nil, fmt.Errorf("read the tree of index %s: %w", root.qualified(), err)
	}
	var tree retypeIndexTree
	var n retypeIndexNode
	if _, err := pgx.ForEachRow(rows, []any{&n.oid, &n.schema, &n.name, &n.relkind, &n.def, &n.parentOID, &n.tableOID, &n.table,
		&n.quotedComment, &n.tablespace, &n.reloptions, &n.replicaIdentity, &n.clustered, &n.backsConstraint, &n.expression, &n.valid}, func() error {
		tree = append(tree, n)
		return nil
	}); err != nil {
		return nil, fmt.Errorf("read the tree of index %s: %w", root.qualified(), err)
	}
	if len(tree) == 0 {
		return nil, fmt.Errorf("%w: index %s is gone", ErrRetypeTreeChanged, root.qualified())
	}
	return tree, nil
}

// treeIndexesSQL selects the OID, quoted qualified name, and storage of
// every index on the table $1 and every table below it, at every depth.
const treeIndexesSQL = `
		WITH RECURSIVE tree(relid) AS (
			SELECT $1::pg_catalog.oid
			UNION
			SELECT i.inhrelid
			FROM pg_catalog.pg_inherits i
			JOIN tree t ON i.inhparent OPERATOR(pg_catalog.=) t.relid
		)
		SELECT c.oid, pg_catalog.quote_ident(n.nspname) OPERATOR(pg_catalog.||) '.' OPERATOR(pg_catalog.||) pg_catalog.quote_ident(c.relname), c.relfilenode
		FROM tree t
		JOIN pg_catalog.pg_index x ON x.indrelid OPERATOR(pg_catalog.=) t.relid
		JOIN pg_catalog.pg_class c ON c.oid OPERATOR(pg_catalog.=) x.indexrelid
		JOIN pg_catalog.pg_namespace n ON n.oid OPERATOR(pg_catalog.=) c.relnamespace
		WHERE c.relkind OPERATOR(pg_catalog.=) 'i'`

// readTreeIndexFilenodes maps the quoted qualified name of every index with
// storage on the tree under tableOID, except those attached under the
// partitioned indexes the swap drops, to its relfilenode. The copies are
// among them. It keys by name, not OID: ALTER COLUMN TYPE recreates every
// index that reads the column under a new OID and the same name, and keeps
// the storage only of one it relabels.
func readTreeIndexFilenodes(ctx context.Context, q querier, tableOID uint32, trees []retypeIndexTree) (map[string]uint32, error) {
	dropped := map[uint32]bool{}
	for _, tree := range trees {
		for _, n := range tree {
			dropped[n.oid] = true
		}
	}
	rows, err := q.Query(ctx, treeIndexesSQL, tableOID)
	if err != nil {
		return nil, fmt.Errorf("read the storage of the indexes under table %d: %w", tableOID, err)
	}
	filenodes := map[string]uint32{}
	var oid, filenode uint32
	var name string
	if _, err := pgx.ForEachRow(rows, []any{&oid, &name, &filenode}, func() error {
		if !dropped[oid] {
			filenodes[name] = filenode
		}
		return nil
	}); err != nil {
		return nil, fmt.Errorf("read the storage of the indexes under table %d: %w", tableOID, err)
	}
	return filenodes, nil
}
