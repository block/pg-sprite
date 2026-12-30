package schemachange

import (
	"context"
	"fmt"
	"maps"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/statement"
)

// BuildShadowTree is BuildShadow for the root of a partition tree, which
// preflight.CheckCopySwapTree proved: in the same one bounded transaction,
// under the same checks, it creates the shadow tree (buildShadowTree), gives
// the shadow root what BuildShadow gives a plain shadow, and runs the gated
// statement retargeted onto the shadow root, from which PostgreSQL carries
// it to every shadow partition. It then proves the shadow tree again, so
// the statement left every partition paired with its shadow under the same
// parent, bound, and key. The proof it returns describes the roots, as
// BuildShadow's describes a plain table, and pairs each leaf through
// Leaves. An empty proof is refused, CauseProofEmpty, and a plain table's
// is preflight.ErrNotPartitionTree.
func BuildShadowTree(ctx context.Context, pool *pgxpool.Pool, lock *dbconn.TableLockSession, target preflight.CopySwapTarget, st statement.Statement, opts Options) (BuiltShadow, error) {
	if err := checkProof(target); err != nil {
		return BuiltShadow{}, err
	}
	if !target.Tree() {
		return BuiltShadow{}, fmt.Errorf("%w: %s.%s, whose shadow BuildShadow builds", preflight.ErrNotPartitionTree, target.Schema(), target.Table())
	}
	return buildShadowFor(ctx, pool, lock, target, st, opts)
}

// recheckShape re-proves the target's shape inside the build's transaction,
// by the check that minted the proof.
func recheckShape(ctx context.Context, tx pgx.Tx, target preflight.CopySwapTarget) error {
	if target.Tree() {
		return preflight.RecheckCopySwapTreeShape(ctx, tx, target)
	}
	return preflight.RecheckCopySwapShape(ctx, tx, target)
}

// createShadowFor creates the target's shadow, under the name ShadowName
// derives and the role the build session set, and returns its OID: a plain
// table's by createShadow, and a tree root's, with the proof of its
// partitions, by buildShadowTree, after which the build session's
// search_path is set again, since the tree build runs on the catalog's
// alone.
func createShadowFor(ctx context.Context, tx pgx.Tx, target preflight.CopySwapTarget, owner string) (uint32, shadowTree, error) {
	if !target.Tree() {
		oid, err := createShadow(ctx, tx, target, ShadowName(target.Schema(), target.Table()), owner)
		return oid, shadowTree{}, err
	}
	tree, err := buildShadowTree(ctx, tx, target, owner)
	if err != nil {
		return 0, shadowTree{}, err
	}
	if err := setSearchPath(ctx, tx, target.Schema()); err != nil {
		return 0, shadowTree{}, err
	}
	return tree.shadowRootOID, tree, nil
}

// reproveShadowTree proves, after the gated statement ran on the shadow
// root, that the shadow tree still pairs with the source tree as the build
// left it, with each shadow partition's grants still its source
// partition's, and returns the proof read now. A plain table's zero tree is
// returned as it is. The bounds and keys are read on the catalog's
// search_path alone, as the build read them, so the comparison is between
// the same renderings; the build session's search_path is set again after.
func reproveShadowTree(ctx context.Context, tx pgx.Tx, tree shadowTree, owner string) (shadowTree, error) {
	if tree.shadowRoot == "" {
		return tree, nil
	}
	if _, err := tx.Exec(ctx, dbconn.LocalSearchPath("pg_catalog")); err != nil {
		return shadowTree{}, fmt.Errorf("set shadow tree search_path: %w", err)
	}
	proved, err := proveShadowTree(ctx, tx, tree.schema, tree.root, tree.rootOID, owner, tree.sourcePartitions())
	if err != nil {
		return shadowTree{}, err
	}
	if err := requirePartitionGrants(ctx, tx, proved); err != nil {
		return shadowTree{}, err
	}
	if err := setSearchPath(ctx, tx, tree.schema); err != nil {
		return shadowTree{}, err
	}
	return proved, nil
}

// sourcePartitions is the source side of the proof, as the catalog read
// it when the shadow tree was built.
func (t shadowTree) sourcePartitions() []treePartition {
	source := make([]treePartition, len(t.partitions))
	for i, p := range t.partitions {
		source[i] = treePartition{oid: p.sourceOID, name: p.source, parent: p.parent, bound: p.bound, partitionKey: p.partitionKey, namespace: t.schema, attachment: p.attachment}
	}
	return source
}

// LeafShadow is one leaf of a partition tree paired with its shadow leaf,
// as a tree's shadow build proved them: the unit a tree's copy, capture,
// and verification each run on, since the roots hold no rows. It answers
// copier.Shadow for that pair, with the copy columns, conversions, and
// conversion fingerprint of the build, which every leaf shares with the
// roots it was derived from.
type LeafShadow struct {
	schema, source, shadow string
	sourceOID, shadowOID   uint32
	copyColumns            []string
	conversions            map[string]string
	conversionFingerprint  string
}

// Schema is the schema holding the tree and its shadow.
func (l LeafShadow) Schema() string { return l.schema }

// SourceTable is the source leaf.
func (l LeafShadow) SourceTable() string { return l.source }

// ShadowTable is the source leaf's shadow leaf.
func (l LeafShadow) ShadowTable() string { return l.shadow }

// SourceOID is the source leaf's pg_class.oid when the shadow was built.
func (l LeafShadow) SourceOID() uint32 { return l.sourceOID }

// ShadowOID is the shadow leaf's pg_class.oid when it was built.
func (l LeafShadow) ShadowOID() uint32 { return l.shadowOID }

// CopyColumns are the columns the source and shadow roots share, in the
// source root's order, which every leaf has under the same names.
func (l LeafShadow) CopyColumns() []string { return append([]string(nil), l.copyColumns...) }

// Conversions are the build's USING expressions, keyed by column.
func (l LeafShadow) Conversions() map[string]string { return maps.Clone(l.conversions) }

// ConversionFingerprint is the build's digest of what the conversions
// resolve among.
func (l LeafShadow) ConversionFingerprint() string { return l.conversionFingerprint }

// Leaves pairs every leaf of a partition tree, at every depth, with its
// shadow leaf, in the order the tree's proof lists them: parents before
// their partitions, by name within a level. A sub-partitioned partition
// holds no rows and is not listed. A plain table's proof has no leaves.
func (b BuiltShadow) Leaves() []LeafShadow {
	var leaves []LeafShadow
	for _, p := range b.tree.partitions {
		if p.partitionKey != "" {
			continue
		}
		leaves = append(leaves, LeafShadow{
			schema: b.schema, source: p.source, shadow: p.shadow,
			sourceOID: p.sourceOID, shadowOID: p.shadowOID,
			copyColumns:           b.copyColumns,
			conversions:           b.conversions,
			conversionFingerprint: b.conversionFingerprint,
		})
	}
	return leaves
}
