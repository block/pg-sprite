package schemachange

import (
	"context"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/block/pg-sprite/pkg/dbconn"
)

// shadowTree is the proof that a partition tree's shadow exists in the
// source schema as a mirror of the source tree: a partitioned shadow root
// with the root's columns, indexes, constraints, and partition key, and
// under it one shadow partition for each source partition, at every depth,
// with the same bound and, for a sub-partitioned partition, the same
// partition key. The copy, capture, checksum, and swap of a tree pair each
// source partition with its shadow partition through it. It mirrors the
// tree as the build read it: a partition attached or detached since is not
// in it, and the tree check under the swap lock is what keeps the proof
// current.
type shadowTree struct {
	schema, root, shadowRoot string
	rootOID, shadowRootOID   uint32
	// partitions lists every partition under the root, parents before
	// their partitions, in the order the tree read returns them.
	partitions []shadowTreePartition
}

// shadowTreePartition is one source partition and its shadow partition.
type shadowTreePartition struct {
	// source, shadow, and parent are names in the tree's schema: the
	// source partition, its shadow partition, and the source partition's
	// parent, the root or a sub-partitioned partition.
	source, shadow, parent string
	// bound is the partition's bound as the server prints it, such as
	// FOR VALUES FROM (0) TO (100) or DEFAULT.
	bound string
	// partitionKey is the partition's own partition key, as
	// pg_get_partkeydef prints it, when it is sub-partitioned, and empty
	// for a leaf.
	partitionKey         string
	sourceOID, shadowOID uint32
	// attachment is the transaction ID that wrote the partition's
	// pg_inherits row: detaching a partition and attaching it again writes
	// a new row, so it differs even when the name, parent, and bound match.
	attachment string
}

// treePartition is one partition of a tree as read from the catalog.
type treePartition struct {
	oid          uint32
	name, parent string
	bound        string
	partitionKey string
	// namespace and relkind are the partition's schema and pg_class.relkind
	// as read: in the tree's schema and a plain or partitioned table for
	// every tree the preflight admitted.
	namespace, relkind string
	// attachment is the xmin of the partition's pg_inherits row.
	attachment string
}

// treeRoot names the root of a partition tree to build the shadow of, and
// judges the count of leaves the build lists against the ceiling the tree
// was admitted under. preflight.CopySwapTarget is one.
type treeRoot interface {
	Schema() string
	Table() string
	AdmitLeafCount(leaves int64) error
}

// buildShadowTree creates, inside the caller's transaction, the shadow of
// the partition tree rooted at tree: the shadow root as CREATE TABLE
// … (LIKE root INCLUDING ALL EXCLUDING IDENTITY) PARTITION BY the root's
// key, in the root's tablespace, then each partition, parents first, as
// CREATE TABLE … PARTITION OF its parent's shadow with the source
// partition's bound and, for a sub-partitioned partition, its own key.
// PostgreSQL gives each shadow partition the indexes, constraints, column
// defaults, NOT NULL, and tablespace of its shadow parent, so a source
// partition that carries anything more of its own is refused,
// CauseShadowPartitionLocal, before anything is created. Every relation it
// creates must be owned by owner, the role the caller has set; it then
// reads the shadow tree back, proves it pairs with the source tree
// partition for partition, and refuses, CauseShadowPartitionLocal, a
// partition whose grants differ from its shadow partition's. The tree
// judges the count of leaves in the list it read before anything is
// created, so the list mirrored is the list the ceiling admitted. A refusal
// after the creates leaves them in the caller's transaction, which rolls
// them back. It reads the source tree once and builds the tree as read;
// the caller's tree check keeps that current.
//
// The key and the bounds are read, and the statements run, with the catalog
// alone on the search_path, so a function, operator class, collation, or
// type outside it is printed schema-qualified and resolves to the same
// object on the shadow. The caller re-asserts its own search_path after.
func buildShadowTree(ctx context.Context, tx pgx.Tx, tree treeRoot, owner string) (shadowTree, error) {
	schema, root := tree.Schema(), tree.Table()
	if _, err := tx.Exec(ctx, dbconn.LocalSearchPath("pg_catalog")); err != nil {
		return shadowTree{}, fmt.Errorf("set shadow tree search_path: %w", err)
	}
	rootOID, err := resolveRelation(ctx, tx, schema, root)
	if err != nil {
		return shadowTree{}, err
	}
	var rootKey, rootTablespace string
	// INV: CO-9 — every catalog name is qualified, so a planted overload in a
	// searched schema cannot answer this read.
	err = tx.QueryRow(ctx, `
		SELECT COALESCE(pg_catalog.pg_get_partkeydef(c.oid), ''),
		       COALESCE((SELECT t.spcname::pg_catalog.text FROM pg_catalog.pg_tablespace t
		                  WHERE t.oid OPERATOR(pg_catalog.=) c.reltablespace), '')
		  FROM pg_catalog.pg_class c
		 WHERE c.oid OPERATOR(pg_catalog.=) $1`, rootOID).Scan(&rootKey, &rootTablespace)
	if err != nil {
		return shadowTree{}, fmt.Errorf("read the partition key of %s.%s: %w", schema, root, err)
	}
	if rootKey == "" {
		return shadowTree{}, fmt.Errorf("%w: %s.%s is not a partitioned table", ErrInvariantViolation, schema, root)
	}
	source, err := readTreePartitions(ctx, tx, schema, rootOID)
	if err != nil {
		return shadowTree{}, err
	}
	if err := tree.AdmitLeafCount(countLeaves(source)); err != nil {
		return shadowTree{}, err
	}
	if err := refusePartitionLocal(ctx, tx, schema, rootOID); err != nil {
		return shadowTree{}, err
	}
	shadowRoot := ShadowName(schema, root)
	for _, name := range append([]string{shadowRoot}, shadowNames(schema, source)...) {
		if err := refuseExistingShadow(ctx, tx, schema, name); err != nil {
			return shadowTree{}, err
		}
	}

	create := "CREATE TABLE " + pgx.Identifier{schema, shadowRoot}.Sanitize() +
		" (LIKE " + pgx.Identifier{schema, root}.Sanitize() + " INCLUDING ALL EXCLUDING IDENTITY) PARTITION BY " + rootKey
	if rootTablespace != "" {
		create += " TABLESPACE " + pgx.Identifier{rootTablespace}.Sanitize()
	}
	if _, err := tx.Exec(ctx, create); err != nil {
		return shadowTree{}, fmt.Errorf("create shadow root %s.%s: %w", schema, shadowRoot, err)
	}
	for _, p := range source {
		if _, err := tx.Exec(ctx, createShadowPartition(schema, p)); err != nil {
			return shadowTree{}, fmt.Errorf("create shadow partition %s.%s for %s.%s: %w", schema, ShadowName(schema, p.name), schema, p.name, err)
		}
	}
	return proveShadowTree(ctx, tx, schema, root, rootOID, owner, source)
}

// countLeaves counts the partitions that hold rows: every one that is not
// itself partitioned.
func countLeaves(partitions []treePartition) int64 {
	var leaves int64
	for _, p := range partitions {
		if p.partitionKey == "" {
			leaves++
		}
	}
	return leaves
}

// createShadowPartition is the statement that creates p's shadow partition
// under its parent's shadow. The bound and key are the server's own
// rendering of the source partition's, read under the catalog-only
// search_path the statement runs under.
func createShadowPartition(schema string, p treePartition) string {
	sql := "CREATE TABLE " + pgx.Identifier{schema, ShadowName(schema, p.name)}.Sanitize() +
		" PARTITION OF " + pgx.Identifier{schema, ShadowName(schema, p.parent)}.Sanitize() + " " + p.bound
	if p.partitionKey != "" {
		sql += " PARTITION BY " + p.partitionKey
	}
	return sql
}

// shadowNames derives each partition's shadow name, in order.
func shadowNames(schema string, partitions []treePartition) []string {
	names := make([]string, len(partitions))
	for i, p := range partitions {
		names[i] = ShadowName(schema, p.name)
	}
	return names
}

// readTreePartitions lists every partition under the partitioned table
// rootOID, at every depth, parents before their partitions and by name
// within a level, with its parent, bound, and own partition key. Every
// partition must be a plain or partitioned table in schema: the copy-and-
// swap preflight refuses a foreign partition and one in another schema, so
// another answer means the tree changed since, and the build fails closed.
func readTreePartitions(ctx context.Context, tx pgx.Tx, schema string, rootOID uint32) ([]treePartition, error) {
	partitions, err := listTreePartitions(ctx, tx, schema, rootOID)
	if err != nil {
		return nil, err
	}
	for _, p := range partitions {
		if p.namespace != schema {
			return nil, fmt.Errorf("%w: partition %s.%s is outside the tree's schema %s", ErrInvariantViolation, p.namespace, p.name, schema)
		}
		if p.relkind != "r" && p.relkind != "p" {
			return nil, fmt.Errorf("%w: partition %s.%s has relkind %q", ErrInvariantViolation, p.namespace, p.name, p.relkind)
		}
	}
	return partitions, nil
}

// listTreePartitions is readTreePartitions without its refusals: every
// partition under rootOID as the catalog lists it, wherever it lives and
// whatever its kind, for a reader that judges the answer itself.
func listTreePartitions(ctx context.Context, tx pgx.Tx, schema string, rootOID uint32) ([]treePartition, error) {
	// INV: CO-9 — every catalog name is qualified, so a planted overload in a
	// searched schema cannot answer this read.
	rows, err := tx.Query(ctx, `
		SELECT p.oid, p.relname::pg_catalog.text, pp.relname::pg_catalog.text, pn.nspname::pg_catalog.text,
		       p.relkind::pg_catalog.text, pg_catalog.pg_get_expr(p.relpartbound, p.oid),
		       COALESCE(pg_catalog.pg_get_partkeydef(p.oid), ''), ih.xmin::pg_catalog.text
		  FROM pg_catalog.pg_partition_tree($1::pg_catalog.oid::pg_catalog.regclass) t
		  JOIN pg_catalog.pg_class p ON p.oid OPERATOR(pg_catalog.=) t.relid
		  JOIN pg_catalog.pg_namespace pn ON pn.oid OPERATOR(pg_catalog.=) p.relnamespace
		  JOIN pg_catalog.pg_class pp ON pp.oid OPERATOR(pg_catalog.=) t.parentrelid
		  JOIN pg_catalog.pg_inherits ih ON ih.inhrelid OPERATOR(pg_catalog.=) p.oid
		   AND ih.inhparent OPERATOR(pg_catalog.=) t.parentrelid
		 WHERE t.level OPERATOR(pg_catalog.>) 0
		 ORDER BY t.level, p.relname`, rootOID)
	if err != nil {
		return nil, fmt.Errorf("read the partitions of %s: %w", schema, err)
	}
	defer rows.Close()
	var partitions []treePartition
	for rows.Next() {
		var p treePartition
		if err := rows.Scan(&p.oid, &p.name, &p.parent, &p.namespace, &p.relkind, &p.bound, &p.partitionKey, &p.attachment); err != nil {
			return nil, fmt.Errorf("read the partitions of %s: %w", schema, err)
		}
		partitions = append(partitions, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read the partitions of %s: %w", schema, err)
	}
	return partitions, nil
}

// partitionLocalQuery reads, for every partition under the root $1, each
// thing it carries of its own that a partition created under its parent
// would not: one row per partition and thing, ordered by partition.
//
// INV: CO-9 — every catalog name is qualified, so a planted overload in a
// searched schema cannot answer this read.
const partitionLocalQuery = `
		WITH parts AS (
			SELECT p.oid, p.relname, t.parentrelid AS parent, p.reloptions, p.reltablespace, p.relrowsecurity,
			       p.relowner, p.relreplident, p.reltoastrelid
			  FROM pg_catalog.pg_partition_tree($1::pg_catalog.oid::pg_catalog.regclass) t
			  JOIN pg_catalog.pg_class p ON p.oid OPERATOR(pg_catalog.=) t.relid
			 WHERE t.level OPERATOR(pg_catalog.>) 0
		)
		SELECT parts.relname::pg_catalog.text, local.what
		  FROM parts
		  JOIN LATERAL (
			SELECT pg_catalog.concat('index ', ic.relname) AS what
			  FROM pg_catalog.pg_index ix
			  JOIN pg_catalog.pg_class ic ON ic.oid OPERATOR(pg_catalog.=) ix.indexrelid
			 WHERE ix.indrelid OPERATOR(pg_catalog.=) parts.oid
			   AND NOT EXISTS (SELECT 1 FROM pg_catalog.pg_inherits ih WHERE ih.inhrelid OPERATOR(pg_catalog.=) ix.indexrelid)
			UNION ALL
			SELECT pg_catalog.concat('CHECK constraint ', k.conname)
			  FROM pg_catalog.pg_constraint k
			 WHERE k.conrelid OPERATOR(pg_catalog.=) parts.oid
			   AND k.contype OPERATOR(pg_catalog.=) 'c' AND k.coninhcount OPERATOR(pg_catalog.=) 0
			UNION ALL
			SELECT pg_catalog.concat('default on column ', a.attname)
			  FROM pg_catalog.pg_attribute a
			  JOIN pg_catalog.pg_attribute pa ON pa.attrelid OPERATOR(pg_catalog.=) parts.parent AND pa.attname OPERATOR(pg_catalog.=) a.attname
			 WHERE a.attrelid OPERATOR(pg_catalog.=) parts.oid AND a.attnum OPERATOR(pg_catalog.>) 0 AND NOT a.attisdropped
			   AND (SELECT pg_catalog.pg_get_expr(d.adbin, d.adrelid) FROM pg_catalog.pg_attrdef d
			         WHERE d.adrelid OPERATOR(pg_catalog.=) a.attrelid AND d.adnum OPERATOR(pg_catalog.=) a.attnum)
			       IS DISTINCT FROM
			       (SELECT pg_catalog.pg_get_expr(d.adbin, d.adrelid) FROM pg_catalog.pg_attrdef d
			         WHERE d.adrelid OPERATOR(pg_catalog.=) pa.attrelid AND d.adnum OPERATOR(pg_catalog.=) pa.attnum)
			UNION ALL
			SELECT pg_catalog.concat('NOT NULL on column ', a.attname)
			  FROM pg_catalog.pg_attribute a
			  JOIN pg_catalog.pg_attribute pa ON pa.attrelid OPERATOR(pg_catalog.=) parts.parent AND pa.attname OPERATOR(pg_catalog.=) a.attname
			 WHERE a.attrelid OPERATOR(pg_catalog.=) parts.oid AND a.attnum OPERATOR(pg_catalog.>) 0 AND NOT a.attisdropped
			   AND a.attnotnull AND NOT pa.attnotnull
			UNION ALL
			SELECT pg_catalog.concat('storage on column ', a.attname)
			  FROM pg_catalog.pg_attribute a
			  JOIN pg_catalog.pg_attribute pa ON pa.attrelid OPERATOR(pg_catalog.=) parts.parent AND pa.attname OPERATOR(pg_catalog.=) a.attname
			 WHERE a.attrelid OPERATOR(pg_catalog.=) parts.oid AND a.attnum OPERATOR(pg_catalog.>) 0 AND NOT a.attisdropped
			   AND a.attstorage OPERATOR(pg_catalog.<>) pa.attstorage
			UNION ALL
			SELECT pg_catalog.concat('compression on column ', a.attname)
			  FROM pg_catalog.pg_attribute a
			  JOIN pg_catalog.pg_attribute pa ON pa.attrelid OPERATOR(pg_catalog.=) parts.parent AND pa.attname OPERATOR(pg_catalog.=) a.attname
			 WHERE a.attrelid OPERATOR(pg_catalog.=) parts.oid AND a.attnum OPERATOR(pg_catalog.>) 0 AND NOT a.attisdropped
			   AND a.attcompression OPERATOR(pg_catalog.<>) pa.attcompression
			UNION ALL
			SELECT 'storage parameters' WHERE parts.reloptions IS NOT NULL
			UNION ALL
			SELECT 'TOAST storage parameters'
			 WHERE EXISTS (SELECT 1 FROM pg_catalog.pg_class tc
			                WHERE tc.oid OPERATOR(pg_catalog.=) parts.reltoastrelid AND tc.reloptions IS NOT NULL)
			UNION ALL
			SELECT 'another tablespace than its parent''s'
			 WHERE parts.reltablespace OPERATOR(pg_catalog.<>) (SELECT pc.reltablespace FROM pg_catalog.pg_class pc WHERE pc.oid OPERATOR(pg_catalog.=) parts.parent)
			UNION ALL
			SELECT 'row-level security'
			 WHERE parts.relrowsecurity
			    OR EXISTS (SELECT 1 FROM pg_catalog.pg_policy pol WHERE pol.polrelid OPERATOR(pg_catalog.=) parts.oid)
			UNION ALL
			SELECT 'an owner other than the root''s'
			 WHERE parts.relowner OPERATOR(pg_catalog.<>) (SELECT r.relowner FROM pg_catalog.pg_class r WHERE r.oid OPERATOR(pg_catalog.=) $1::pg_catalog.oid)
			UNION ALL
			SELECT 'a comment on it or a column'
			 WHERE EXISTS (SELECT 1 FROM pg_catalog.pg_description d
			                WHERE d.objoid OPERATOR(pg_catalog.=) parts.oid
			                  AND d.classoid OPERATOR(pg_catalog.=) 'pg_catalog.pg_class'::pg_catalog.regclass)
			UNION ALL
			SELECT 'a replica identity other than DEFAULT' WHERE parts.relreplident OPERATOR(pg_catalog.<>) 'd'
			UNION ALL
			SELECT pg_catalog.concat('statistics target on column ', a.attname)
			  FROM pg_catalog.pg_attribute a
			  JOIN pg_catalog.pg_attribute pa ON pa.attrelid OPERATOR(pg_catalog.=) parts.parent AND pa.attname OPERATOR(pg_catalog.=) a.attname
			 WHERE a.attrelid OPERATOR(pg_catalog.=) parts.oid AND a.attnum OPERATOR(pg_catalog.>) 0 AND NOT a.attisdropped
			   AND COALESCE(a.attstattarget, -1) OPERATOR(pg_catalog.<>) COALESCE(pa.attstattarget, -1)
			UNION ALL
			SELECT pg_catalog.concat('statistics object ', s.stxname)
			  FROM pg_catalog.pg_statistic_ext s
			 WHERE s.stxrelid OPERATOR(pg_catalog.=) parts.oid
		  ) local ON true
		 ORDER BY parts.relname, local.what`

// refusePartitionLocal refuses, CauseShadowPartitionLocal, a tree any of
// whose partitions carries something of its own that its shadow partition,
// created under the shadow parent, would not have. Grants are compared
// after the build, by requirePartitionGrants. The detail names the first
// partitions and what each carries.
func refusePartitionLocal(ctx context.Context, tx pgx.Tx, schema string, rootOID uint32) error {
	locals, err := readPartitionLocals(ctx, tx, schema, rootOID)
	if err != nil {
		return err
	}
	if len(locals) == 0 {
		return nil
	}
	return refuse(CauseShadowPartitionLocal, nil, "%s", partitionLocalDetail(schema, locals))
}

// refuseShadowPartitionLocal refuses, CauseSchemaDrift, a shadow tree any
// of whose shadow partitions now carries something of its own: the build
// created each under its shadow parent and the gated statement ran on the
// shadow root, so neither gave one an index, constraint, default, or other
// object its parent lacks, and one there was added since. The swap would
// make it live unreviewed, and a CHECK constraint, say, would then reject
// the application's writes to that partition.
func refuseShadowPartitionLocal(ctx context.Context, tx pgx.Tx, tree shadowTree) error {
	locals, err := readPartitionLocals(ctx, tx, tree.schema, tree.shadowRootOID)
	if err != nil {
		return err
	}
	if len(locals) == 0 {
		return nil
	}
	// INV: ST-5
	return refuse(CauseSchemaDrift, nil, "the shadow tree of %s.%s changed since the build: %s; run the schema change again with --restart, which builds a new shadow tree",
		tree.schema, tree.root, partitionLocalClauses(tree.schema, locals))
}

// readPartitionLocals reads what each partition under the root rootOID
// carries of its own, one entry per partition, in partitionLocalQuery's
// order.
func readPartitionLocals(ctx context.Context, tx pgx.Tx, schema string, rootOID uint32) ([]partitionLocal, error) {
	rows, err := tx.Query(ctx, partitionLocalQuery, rootOID)
	if err != nil {
		return nil, fmt.Errorf("read what the partitions of %s carry of their own: %w", schema, err)
	}
	defer rows.Close()
	var locals []partitionLocal
	for rows.Next() {
		var partition, what string
		if err := rows.Scan(&partition, &what); err != nil {
			return nil, fmt.Errorf("read what the partitions of %s carry of their own: %w", schema, err)
		}
		if n := len(locals); n > 0 && locals[n-1].partition == partition {
			locals[n-1].carries = append(locals[n-1].carries, what)
			continue
		}
		locals = append(locals, partitionLocal{partition: partition, carries: []string{what}})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read what the partitions of %s carry of their own: %w", schema, err)
	}
	return locals, nil
}

// partitionLocal is one partition and what it carries of its own.
type partitionLocal struct {
	partition string
	carries   []string
}

// maxNamedPartitions caps how many partitions a shadow-partition-local
// refusal names, so a tree of thousands of partitions refuses in a line a
// host can render.
const maxNamedPartitions = 5

// partitionLocalClauses names the first partitions and what each
// carries, then how many more there are.
func partitionLocalClauses(schema string, locals []partitionLocal) string {
	named := locals[:min(len(locals), maxNamedPartitions)]
	clauses := make([]string, len(named), len(named)+1)
	for i, l := range named {
		clauses[i] = fmt.Sprintf("partition %s.%s has %s", schema, l.partition, strings.Join(l.carries, ", "))
	}
	if more := len(locals) - len(named); more > 0 {
		clauses = append(clauses, fmt.Sprintf("and %d more partitions", more))
	}
	return strings.Join(clauses, "; ")
}

// partitionLocalDetail is the source refusal's detail: the first
// partitions and what each carries, how many more there are, and what the
// operator does about it.
func partitionLocalDetail(schema string, locals []partitionLocal) string {
	return partitionLocalClauses(schema, locals) + "; a shadow partition has only what its parent gives it, " +
		"so give the root what the partitions carry, or remove it from them, then run the schema change again"
}

// proveShadowTree reads the shadow tree back and returns its proof once it
// pairs with the source tree: the same number of partitions, and for each
// source partition a shadow partition under its parent's shadow with the
// same bound and partition key, every relation owned by owner, and every
// shadow partition granting what its source partition grants.
func proveShadowTree(ctx context.Context, tx pgx.Tx, schema, root string, rootOID uint32, owner string, source []treePartition) (shadowTree, error) {
	shadowRoot := ShadowName(schema, root)
	shadowRootOID, err := resolveRelation(ctx, tx, schema, shadowRoot)
	if err != nil {
		return shadowTree{}, err
	}
	shadows, err := readTreePartitions(ctx, tx, schema, shadowRootOID)
	if err != nil {
		return shadowTree{}, err
	}
	tree := shadowTree{schema: schema, root: root, shadowRoot: shadowRoot, rootOID: rootOID, shadowRootOID: shadowRootOID}
	if unpaired := tree.pair(source, shadows); len(unpaired) > 0 {
		return shadowTree{}, fmt.Errorf("%w: the shadow tree of %s.%s does not pair with the source: %s", ErrInvariantViolation, schema, root, strings.Join(unpaired, "; "))
	}
	if err := requireTreeOwner(ctx, tx, schema, shadowRootOID, owner); err != nil {
		return shadowTree{}, err
	}
	if err := requirePartitionGrants(ctx, tx, tree); err != nil {
		return shadowTree{}, err
	}
	return tree, nil
}

// pair fills the tree's partitions from the source partitions and the
// shadow partitions as read, pairing each source partition with the shadow
// partition wearing its derived name, and describes everything that does
// not pair: a source partition with no shadow partition, a shadow partition
// no source partition derives, and a pair whose shadow is under another
// parent's shadow or has another bound or partition key.
func (t *shadowTree) pair(source, shadows []treePartition) []string {
	byName := make(map[string]treePartition, len(shadows))
	for _, s := range shadows {
		byName[s.name] = s
	}
	var unpaired []string
	for _, p := range source {
		s, ok := byName[ShadowName(t.schema, p.name)]
		if !ok {
			unpaired = append(unpaired, fmt.Sprintf("partition %s.%s has no shadow partition", t.schema, p.name))
			continue
		}
		delete(byName, s.name)
		if mismatch := pairMismatch(t.schema, p, s); mismatch != "" {
			unpaired = append(unpaired, mismatch)
			continue
		}
		t.partitions = append(t.partitions, shadowTreePartition{
			source: p.name, shadow: s.name, parent: p.parent,
			bound: p.bound, partitionKey: p.partitionKey,
			sourceOID: p.oid, shadowOID: s.oid, attachment: p.attachment,
		})
	}
	for _, s := range shadows {
		if _, left := byName[s.name]; left {
			unpaired = append(unpaired, fmt.Sprintf("shadow partition %s.%s pairs no partition of the tree", t.schema, s.name))
		}
	}
	return unpaired
}

// pairMismatch describes how shadow partition s fails to mirror source
// partition p, or returns "" when it mirrors it.
func pairMismatch(schema string, p, s treePartition) string {
	switch {
	case s.namespace != schema:
		return fmt.Sprintf("shadow partition %s.%s of %s is outside the tree's schema %s", s.namespace, s.name, p.name, schema)
	case s.relkind != shadowRelkind(p.partitionKey != ""):
		return fmt.Sprintf("shadow partition %s.%s of %s has relkind %q, not %q", schema, s.name, p.name, s.relkind, shadowRelkind(p.partitionKey != ""))
	case s.parent != ShadowName(schema, p.parent):
		return fmt.Sprintf("shadow partition %s.%s of %s is under %s, not the shadow of %s", schema, s.name, p.name, s.parent, p.parent)
	case s.bound != p.bound:
		return fmt.Sprintf("shadow partition %s.%s has bound %q, %s has %q", schema, s.name, s.bound, p.name, p.bound)
	case s.partitionKey != p.partitionKey:
		return fmt.Sprintf("shadow partition %s.%s has partition key %q, %s has %q", schema, s.name, s.partitionKey, p.name, p.partitionKey)
	}
	return ""
}

// requirePartitionGrants refuses, CauseShadowPartitionLocal, a tree any
// source partition of which grants something on itself or one of its
// columns that its shadow partition does not, or the other way round. It
// compares the effective grants after the build, grantee, privilege, and
// grant option alike and grantor aside, rather than refusing any partition
// with explicit grants: a schema's default privileges give a source
// partition and its shadow partition the same grants at CREATE, and such a
// tree builds.
func requirePartitionGrants(ctx context.Context, tx pgx.Tx, tree shadowTree) error {
	sources := make([]uint32, len(tree.partitions))
	shadows := make([]uint32, len(tree.partitions))
	for i, p := range tree.partitions {
		sources[i], shadows[i] = p.sourceOID, p.shadowOID
	}
	// INV: CO-9 — every catalog name is qualified, so a planted overload in a
	// searched schema cannot answer this read.
	rows, err := tx.Query(ctx, `
		WITH pairs AS (
			SELECT pair.source, pair.shadow
			  FROM ROWS FROM (pg_catalog.unnest($1::pg_catalog.oid[]), pg_catalog.unnest($2::pg_catalog.oid[])) AS pair(source, shadow)
		), grants AS (
			SELECT c.oid AS rel, NULL::pg_catalog.name AS col, g.grantee, g.privilege_type, g.is_grantable
			  FROM pg_catalog.pg_class c,
			       pg_catalog.aclexplode(COALESCE(c.relacl, pg_catalog.acldefault('r', c.relowner))) g
			 WHERE c.oid OPERATOR(pg_catalog.=) ANY ($1::pg_catalog.oid[] OPERATOR(pg_catalog.||) $2::pg_catalog.oid[])
			UNION ALL
			SELECT a.attrelid, a.attname, g.grantee, g.privilege_type, g.is_grantable
			  FROM pg_catalog.pg_attribute a, pg_catalog.aclexplode(a.attacl) g
			 WHERE a.attrelid OPERATOR(pg_catalog.=) ANY ($1::pg_catalog.oid[] OPERATOR(pg_catalog.||) $2::pg_catalog.oid[])
			   AND a.attnum OPERATOR(pg_catalog.>) 0 AND NOT a.attisdropped
		)
		SELECT src.relname::pg_catalog.text
		  FROM pairs
		  JOIN pg_catalog.pg_class src ON src.oid OPERATOR(pg_catalog.=) pairs.source
		 WHERE EXISTS (
			(SELECT col, grantee, privilege_type, is_grantable FROM grants WHERE rel OPERATOR(pg_catalog.=) pairs.source
			 EXCEPT
			 SELECT col, grantee, privilege_type, is_grantable FROM grants WHERE rel OPERATOR(pg_catalog.=) pairs.shadow)
			UNION ALL
			(SELECT col, grantee, privilege_type, is_grantable FROM grants WHERE rel OPERATOR(pg_catalog.=) pairs.shadow
			 EXCEPT
			 SELECT col, grantee, privilege_type, is_grantable FROM grants WHERE rel OPERATOR(pg_catalog.=) pairs.source))
		 ORDER BY src.relname`, sources, shadows)
	if err != nil {
		return fmt.Errorf("compare the grants of the partitions of %s with their shadows': %w", tree.schema, err)
	}
	partitions, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return fmt.Errorf("compare the grants of the partitions of %s with their shadows': %w", tree.schema, err)
	}
	if len(partitions) == 0 {
		return nil
	}
	locals := make([]partitionLocal, len(partitions))
	for i, partition := range partitions {
		locals[i] = partitionLocal{partition: partition, carries: []string{"grants that differ from its shadow partition's"}}
	}
	return refuse(CauseShadowPartitionLocal, nil, "%s", partitionLocalDetail(tree.schema, locals))
}

// requireTreeOwner refuses, CauseShadowOwner, a shadow tree any relation of
// which is not owned by owner: the session created them under the role the
// caller set, so another owner means the role is not the source's owner.
func requireTreeOwner(ctx context.Context, tx pgx.Tx, schema string, shadowRootOID uint32, owner string) error {
	var others []string
	// INV: CO-9 — every catalog name is qualified, so a planted overload in a
	// searched schema cannot answer this read.
	err := tx.QueryRow(ctx, `
		SELECT COALESCE(pg_catalog.array_agg(pg_catalog.concat(c.relname, ' by ', pg_catalog.pg_get_userbyid(c.relowner)) ORDER BY c.relname), '{}')
		  FROM pg_catalog.pg_partition_tree($1::pg_catalog.oid::pg_catalog.regclass) t
		  JOIN pg_catalog.pg_class c ON c.oid OPERATOR(pg_catalog.=) t.relid
		 WHERE pg_catalog.pg_get_userbyid(c.relowner) OPERATOR(pg_catalog.<>) $2`, shadowRootOID, owner).Scan(&others)
	if err != nil {
		return fmt.Errorf("read owners of the shadow tree in %s: %w", schema, err)
	}
	if len(others) > 0 {
		// INV: ST-5
		return refuse(CauseShadowOwner, nil, "shadow tree relations in %s are owned by others than %s: %s", schema, owner, strings.Join(others, ", "))
	}
	return nil
}
