package schemachange

import (
	"context"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/statement"
)

// InspectShadowTree is InspectShadow for the root of a partition tree, the
// resume's read of the shadow tree an earlier BuildShadowTree left: under
// the same checks, it proves the shadow root a partitioned table owned by
// the source's owner, and the shadow tree still paired with the source tree
// partition for partition (inspectShadowTree), then derives the proof as
// InspectShadow derives a plain table's, with each leaf paired through
// Leaves as the build paired it. A source tree whose partitions changed
// since the build is CausePartitionTreeDrift. A plain table's proof is
// preflight.ErrNotPartitionTree.
func InspectShadowTree(ctx context.Context, pool *pgxpool.Pool, lock *dbconn.TableLockSession, target preflight.CopySwapTarget, st statement.Statement, opts Options) (BuiltShadow, error) {
	if !target.Tree() {
		return BuiltShadow{}, fmt.Errorf("%w: %s.%s, whose shadow InspectShadow inspects", preflight.ErrNotPartitionTree, target.Schema(), target.Table())
	}
	return inspectShadowFor(ctx, pool, lock, target, st, opts)
}

// resolveInspectedShadow resolves the target's shadow as inspectShadow
// inspects it: a plain table, or for a tree's proof a partitioned table
// whose partitions pair with the source tree's (inspectShadowTree), owned
// by owner. It returns the shadow's OID and, for a tree, the pairing.
func resolveInspectedShadow(ctx context.Context, tx pgx.Tx, target preflight.CopySwapTarget, owner string) (uint32, shadowTree, error) {
	shadowOID, err := resolveShadowKind(ctx, tx, target.Schema(), ShadowName(target.Schema(), target.Table()), owner, shadowRelkind(target.Tree()))
	if err != nil {
		return 0, shadowTree{}, err
	}
	if !target.Tree() {
		return shadowOID, shadowTree{}, nil
	}
	tree, err := inspectShadowTree(ctx, tx, target, shadowOID, owner)
	return shadowOID, tree, err
}

// inspectShadowTree reads, in the inspection's transaction, the partitions
// under the proven source root and under the shadow root shadowRootOID,
// and returns the tree proof that pairs them. The root is the proof's OID,
// which the shape recheck has confirmed. Partition maintenance on the source is DDL that
// no copy or change announced, and a shadow tree no longer mirroring the
// source holds rows under the wrong bounds, so anything that does not pair
// refuses the resume, CausePartitionTreeDrift, whichever side changed:
// either way the run starts over with a new shadow tree. Every relation of
// the shadow tree must be owned by owner. The bounds and keys are read on
// the catalog's search_path alone, as the build read them; the session's
// search_path is set again after.
func inspectShadowTree(ctx context.Context, tx pgx.Tx, target preflight.CopySwapTarget, shadowRootOID uint32, owner string) (shadowTree, error) {
	schema, root, rootOID := target.Schema(), target.Table(), target.OID()
	if _, err := tx.Exec(ctx, dbconn.LocalSearchPath("pg_catalog")); err != nil {
		return shadowTree{}, fmt.Errorf("set shadow tree search_path: %w", err)
	}
	source, err := readTreePartitions(ctx, tx, schema, rootOID)
	if err != nil {
		return shadowTree{}, err
	}
	shadows, err := readTreePartitions(ctx, tx, schema, shadowRootOID)
	if err != nil {
		return shadowTree{}, err
	}
	tree := shadowTree{schema: schema, root: root, shadowRoot: ShadowName(schema, root), rootOID: rootOID, shadowRootOID: shadowRootOID}
	if unpaired := tree.pair(source, shadows); len(unpaired) > 0 {
		// INV: ST-6
		return shadowTree{}, refuse(CausePartitionTreeDrift, nil, "the partition tree rooted at %s.%s no longer pairs with the shadow tree its run built: %s; "+
			"pause partition maintenance on the tree, then run the schema change again with --restart, which builds a new shadow tree",
			schema, root, strings.Join(unpaired, "; "))
	}
	if err := requireTreeOwner(ctx, tx, schema, shadowRootOID, owner); err != nil {
		return shadowTree{}, err
	}
	if err := setSearchPath(ctx, tx, schema); err != nil {
		return shadowTree{}, err
	}
	return tree, nil
}

// resolveDroppableShadow resolves the target's shadow as dropShadow drops
// it: a plain table, or for a tree's proof a partitioned table nothing
// under which is foreign to the engine (requireDroppableShadowTree), owned
// by the proof's owner.
func resolveDroppableShadow(ctx context.Context, tx pgx.Tx, target provenTable) error {
	shadowOID, err := resolveShadowKind(ctx, tx, target.Schema(), ShadowName(target.Schema(), target.Table()), target.OwnerRole(), shadowRelkind(target.Tree()))
	if err != nil {
		return err
	}
	if !target.Tree() {
		return nil
	}
	return requireDroppableShadowTree(ctx, tx, target, shadowOID)
}

// requireDroppableShadowTree refuses, CauseForeignRelation, to drop the
// shadow root shadowRootOID while any relation under it, at any depth, is
// not a shadow this engine created: one that does not wear a shadow's name
// (isShadowName) or is owned by another role than the proof's owner.
// Dropping the root drops every partition under it, so a table attached to
// it by hand would go with it. The source tree is not consulted: a discard
// may run after the source is gone.
func requireDroppableShadowTree(ctx context.Context, tx pgx.Tx, target provenTable, shadowRootOID uint32) error {
	schema, owner := target.Schema(), target.OwnerRole()
	// INV: CO-9 — every catalog name is qualified, so a planted overload in a
	// searched schema cannot answer this read.
	rows, err := tx.Query(ctx, `
		SELECT c.relname::pg_catalog.text, pg_catalog.pg_get_userbyid(c.relowner)
		  FROM pg_catalog.pg_partition_tree($1::pg_catalog.oid::pg_catalog.regclass) t
		  JOIN pg_catalog.pg_class c ON c.oid OPERATOR(pg_catalog.=) t.relid
		 WHERE t.level OPERATOR(pg_catalog.>) 0
		 ORDER BY c.relname`, shadowRootOID)
	if err != nil {
		return fmt.Errorf("read the partitions of the shadow tree in %s: %w", schema, err)
	}
	defer rows.Close()
	var foreign []string
	for rows.Next() {
		var name, relOwner string
		if err := rows.Scan(&name, &relOwner); err != nil {
			return fmt.Errorf("read the partitions of the shadow tree in %s: %w", schema, err)
		}
		if !isShadowName(name) || relOwner != owner {
			foreign = append(foreign, fmt.Sprintf("%s owned by %s", name, relOwner))
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("read the partitions of the shadow tree in %s: %w", schema, err)
	}
	if len(foreign) > 0 {
		// INV: ST-5
		return refuse(CauseForeignRelation, nil, "the shadow tree in %s holds partitions this engine did not create, which dropping it would drop: %s",
			schema, strings.Join(foreign, ", "))
	}
	return nil
}
