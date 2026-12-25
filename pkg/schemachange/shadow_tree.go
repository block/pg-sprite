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
// source partition with its shadow partition through it.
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
}

// buildShadowTree creates, inside the caller's transaction, the shadow of
// the partition tree rooted at schema.root: the shadow root as CREATE TABLE
// … (LIKE root INCLUDING ALL EXCLUDING IDENTITY) PARTITION BY the root's
// key, then each partition, parents first, as CREATE TABLE … PARTITION OF
// its parent's shadow with the source partition's bound and, for a
// sub-partitioned partition, its own key. PostgreSQL gives each shadow
// partition the indexes, constraints, column defaults, and NOT NULL of its
// shadow parent, so a source partition that carries anything more of its
// own is refused, CauseShadowPartitionLocal, before anything is created.
// Every relation it creates must be owned by owner, the role the caller has
// set; it then reads the shadow tree back, proves it pairs with the source
// tree partition for partition, and gives each shadow partition its source
// partition's replica identity, comment, and grants (partitionFidelity).
//
// The key and the bounds are read, and the statements run, with the catalog
// alone on the search_path, so a function, operator class, collation, or
// type outside it is printed schema-qualified and resolves to the same
// object on the shadow. The caller re-asserts its own search_path after.
func buildShadowTree(ctx context.Context, tx pgx.Tx, schema, root, owner string) (shadowTree, error) {
	if _, err := tx.Exec(ctx, dbconn.LocalSearchPath("pg_catalog")); err != nil {
		return shadowTree{}, fmt.Errorf("set shadow tree search_path: %w", err)
	}
	rootOID, err := resolveRelation(ctx, tx, schema, root)
	if err != nil {
		return shadowTree{}, err
	}
	var rootKey string
	if err := tx.QueryRow(ctx, `SELECT COALESCE(pg_catalog.pg_get_partkeydef($1), '')`, rootOID).Scan(&rootKey); err != nil {
		return shadowTree{}, fmt.Errorf("read the partition key of %s.%s: %w", schema, root, err)
	}
	if rootKey == "" {
		return shadowTree{}, fmt.Errorf("%w: %s.%s is not a partitioned table", ErrInvariantViolation, schema, root)
	}
	source, err := readTreePartitions(ctx, tx, schema, rootOID)
	if err != nil {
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
	if _, err := tx.Exec(ctx, create); err != nil {
		return shadowTree{}, fmt.Errorf("create shadow root %s.%s: %w", schema, shadowRoot, err)
	}
	for _, p := range source {
		if _, err := tx.Exec(ctx, createShadowPartition(schema, p)); err != nil {
			return shadowTree{}, fmt.Errorf("create shadow partition %s.%s for %s.%s: %w", schema, ShadowName(schema, p.name), schema, p.name, err)
		}
	}
	tree, err := proveShadowTree(ctx, tx, schema, root, rootOID, owner, source)
	if err != nil {
		return shadowTree{}, err
	}
	if err := mirrorPartitionFidelity(ctx, tx, tree); err != nil {
		return shadowTree{}, err
	}
	return tree, nil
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
		       COALESCE(pg_catalog.pg_get_partkeydef(p.oid), '')
		  FROM pg_catalog.pg_partition_tree($1::pg_catalog.oid::pg_catalog.regclass) t
		  JOIN pg_catalog.pg_class p ON p.oid OPERATOR(pg_catalog.=) t.relid
		  JOIN pg_catalog.pg_namespace pn ON pn.oid OPERATOR(pg_catalog.=) p.relnamespace
		  JOIN pg_catalog.pg_class pp ON pp.oid OPERATOR(pg_catalog.=) t.parentrelid
		 WHERE t.level OPERATOR(pg_catalog.>) 0
		 ORDER BY t.level, p.relname`, rootOID)
	if err != nil {
		return nil, fmt.Errorf("read the partitions of %s: %w", schema, err)
	}
	defer rows.Close()
	var partitions []treePartition
	for rows.Next() {
		var p treePartition
		if err := rows.Scan(&p.oid, &p.name, &p.parent, &p.namespace, &p.relkind, &p.bound, &p.partitionKey); err != nil {
			return nil, fmt.Errorf("read the partitions of %s: %w", schema, err)
		}
		partitions = append(partitions, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read the partitions of %s: %w", schema, err)
	}
	return partitions, nil
}

// refusePartitionLocal refuses, CauseShadowPartitionLocal, a tree any of
// whose partitions carries something of its own that its shadow partition,
// created under the shadow parent, would not have. The detail names every
// partition and what it carries.
func refusePartitionLocal(ctx context.Context, tx pgx.Tx, schema string, rootOID uint32) error {
	rows, err := tx.Query(ctx, partitionLocalQuery, rootOID)
	if err != nil {
		return fmt.Errorf("read what the partitions of %s carry of their own: %w", schema, err)
	}
	defer rows.Close()
	var order []string
	carried := map[string][]string{}
	for rows.Next() {
		var partition, what string
		if err := rows.Scan(&partition, &what); err != nil {
			return fmt.Errorf("read what the partitions of %s carry of their own: %w", schema, err)
		}
		if _, seen := carried[partition]; !seen {
			order = append(order, partition)
		}
		carried[partition] = append(carried[partition], what)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("read what the partitions of %s carry of their own: %w", schema, err)
	}
	if len(order) == 0 {
		return nil
	}
	parts := make([]string, len(order))
	for i, partition := range order {
		parts[i] = fmt.Sprintf("partition %s.%s has %s", schema, partition, strings.Join(carried[partition], ", "))
	}
	return refuse(CauseShadowPartitionLocal, nil, "%s; a shadow partition has only what its parent gives it", strings.Join(parts, "; "))
}

// partitionLocalQuery lists, for every partition under the root $1 at
// every depth, each thing it carries of its own, one row per thing, by
// partition and then by what it is.
//
// INV: CO-9 — every catalog name is qualified, so a planted overload in a
// searched schema cannot answer this read.
const partitionLocalQuery = `
		WITH parts AS (
			SELECT p.oid, p.relname, t.parentrelid AS parent, p.reloptions, p.reltablespace, p.relacl, p.relrowsecurity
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
			SELECT 'storage parameters' WHERE parts.reloptions IS NOT NULL
			UNION ALL
			SELECT 'another tablespace than its parent''s'
			 WHERE parts.reltablespace OPERATOR(pg_catalog.<>) (SELECT pc.reltablespace FROM pg_catalog.pg_class pc WHERE pc.oid OPERATOR(pg_catalog.=) parts.parent)
			UNION ALL
			SELECT 'explicit grants' WHERE parts.relacl IS NOT NULL
			UNION ALL
			SELECT pg_catalog.concat('grants on column ', a.attname)
			  FROM pg_catalog.pg_attribute a
			 WHERE a.attrelid OPERATOR(pg_catalog.=) parts.oid AND a.attnum OPERATOR(pg_catalog.>) 0 AND NOT a.attisdropped
			   AND a.attacl IS NOT NULL
			UNION ALL
			SELECT 'row-level security'
			 WHERE parts.relrowsecurity
			    OR EXISTS (SELECT 1 FROM pg_catalog.pg_policy pol WHERE pol.polrelid OPERATOR(pg_catalog.=) parts.oid)
		  ) local ON true
		 ORDER BY parts.relname, local.what`

// proveShadowTree reads the shadow tree back and returns its proof once it
// pairs with the source tree: the same number of partitions, and for each
// source partition a shadow partition under its parent's shadow with the
// same bound and partition key, every relation owned by owner.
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
			sourceOID: p.oid, shadowOID: s.oid,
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
	case s.parent != ShadowName(schema, p.parent):
		return fmt.Sprintf("shadow partition %s.%s of %s is under %s, not the shadow of %s", schema, s.name, p.name, s.parent, p.parent)
	case s.bound != p.bound:
		return fmt.Sprintf("shadow partition %s.%s has bound %q, %s has %q", schema, s.name, s.bound, p.name, p.bound)
	case s.partitionKey != p.partitionKey:
		return fmt.Sprintf("shadow partition %s.%s has partition key %q, %s has %q", schema, s.name, s.partitionKey, p.name, p.partitionKey)
	}
	return ""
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
