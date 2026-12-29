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
//
// Leaves are paired by name, parent, bound, and key, and each reports the
// source leaf's OID as the catalog lists it now, not the OID the build
// paired: a source partition dropped and created again under the same name
// and bound since the build pairs with the old shadow leaf. The caller
// that resumes a tree compares each leaf's SourceOID and ShadowOID with
// the ones its build recorded before it continues a copy into that leaf.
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
// the shadow tree must be owned by owner, and every shadow partition must
// grant what its source partition grants now (requirePartitionGrants), as
// the build required, so a grant or revoke on a partition since the build
// is refused rather than carried to the swap. The bounds and keys are read on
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
	// The shadow side is listed without readTreePartitions' refusals: a
	// partition attached to the shadow root by hand, from another schema or
	// of another kind, is drift the pairing names, not an engine fault.
	shadows, err := listTreePartitions(ctx, tx, schema, shadowRootOID)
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
	if err := requirePartitionGrants(ctx, tx, tree); err != nil {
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
// not a shadow this engine created: one outside the proof's schema, one
// that does not wear a shadow's name (isShadowName), one owned by another
// role than the proof's owner, or one attached by another transaction than
// the one that attached the rest. The build attaches every shadow
// partition in its one transaction, so a table attached to the shadow root
// by hand later stands out by its pg_inherits row even when it wears a
// shadow's name. Dropping the root drops every partition under it, so a
// table attached to it by hand would go with it. The shadow root is locked
// ACCESS EXCLUSIVE, as the DROP would lock it, before the tree is read, so
// no ATTACH can land between the read and the drop. The source tree is not
// consulted: a discard may run after the source is gone.
func requireDroppableShadowTree(ctx context.Context, tx pgx.Tx, target provenTable, shadowRootOID uint32) error {
	schema, owner := target.Schema(), target.OwnerRole()
	shadowRoot := pgx.Identifier{schema, ShadowName(schema, target.Table())}.Sanitize()
	if _, err := tx.Exec(ctx, "LOCK TABLE "+shadowRoot+" IN ACCESS EXCLUSIVE MODE"); err != nil {
		return fmt.Errorf("lock shadow root %s: %w", shadowRoot, err)
	}
	partitions, err := readShadowTreeMembers(ctx, tx, schema, shadowRootOID)
	if err != nil {
		return err
	}
	built := shadowTreeMember{namespace: schema, owner: owner, attachment: commonAttachment(partitions)}
	if foreign := foreignShadowMembers(built, partitions); len(foreign) > 0 {
		// INV: ST-5
		return refuse(CauseForeignRelation, nil, "the shadow tree in %s holds partitions this engine did not create, which dropping it would drop: %s",
			schema, strings.Join(foreign, ", "))
	}
	return nil
}

// shadowTreeMember is one relation under a shadow root, as the drop's
// check reads it.
type shadowTreeMember struct {
	name, namespace, owner string
	// attachment is the xmin of the relation's pg_inherits row: the
	// transaction that attached it to its parent.
	attachment string
}

// readShadowTreeMembers lists every relation under the shadow root, at any
// depth, with its schema, owner, and attaching transaction.
func readShadowTreeMembers(ctx context.Context, tx pgx.Tx, schema string, shadowRootOID uint32) ([]shadowTreeMember, error) {
	// INV: CO-9 — every catalog name is qualified, so a planted overload in a
	// searched schema cannot answer this read.
	rows, err := tx.Query(ctx, `
		SELECT c.relname::pg_catalog.text, n.nspname::pg_catalog.text,
		       pg_catalog.pg_get_userbyid(c.relowner), ih.xmin::pg_catalog.text
		  FROM pg_catalog.pg_partition_tree($1::pg_catalog.oid::pg_catalog.regclass) t
		  JOIN pg_catalog.pg_class c ON c.oid OPERATOR(pg_catalog.=) t.relid
		  JOIN pg_catalog.pg_namespace n ON n.oid OPERATOR(pg_catalog.=) c.relnamespace
		  JOIN pg_catalog.pg_inherits ih ON ih.inhrelid OPERATOR(pg_catalog.=) c.oid
		   AND ih.inhparent OPERATOR(pg_catalog.=) t.parentrelid
		 WHERE t.level OPERATOR(pg_catalog.>) 0
		 ORDER BY c.relname`, shadowRootOID)
	if err != nil {
		return nil, fmt.Errorf("read the partitions of the shadow tree in %s: %w", schema, err)
	}
	members, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (shadowTreeMember, error) {
		var m shadowTreeMember
		err := row.Scan(&m.name, &m.namespace, &m.owner, &m.attachment)
		return m, err
	})
	if err != nil {
		return nil, fmt.Errorf("read the partitions of the shadow tree in %s: %w", schema, err)
	}
	return members, nil
}

// foreignShadowMembers names each member the build did not create: one
// that does not wear a shadow's name, or differs from built, the schema,
// owner, and attaching transaction every member the build created shares.
func foreignShadowMembers(built shadowTreeMember, members []shadowTreeMember) []string {
	var foreign []string
	for _, m := range members {
		if !m.createdLike(built) {
			foreign = append(foreign, fmt.Sprintf("%s.%s owned by %s", m.namespace, m.name, m.owner))
		}
	}
	return foreign
}

// createdLike reports whether the member wears a shadow's name and shares
// built's schema, owner, and attaching transaction.
func (m shadowTreeMember) createdLike(built shadowTreeMember) bool {
	return isShadowName(m.name) && m.namespace == built.namespace && m.owner == built.owner && m.attachment == built.attachment
}

// commonAttachment is the attaching transaction most members share. With
// two attachments equally common, the build's cannot be told apart, and
// every member then counts as foreign to some other: it returns "", which
// matches none.
func commonAttachment(members []shadowTreeMember) string {
	counts := make(map[string]int, 1)
	for _, m := range members {
		counts[m.attachment]++
	}
	var common string
	best, tied := 0, false
	for attachment, n := range counts {
		switch {
		case n > best:
			common, best, tied = attachment, n, false
		case n == best:
			tied = true
		}
	}
	if tied {
		return ""
	}
	return common
}
