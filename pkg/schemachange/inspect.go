package schemachange

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/internal/chunksql"
	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/schemadiff"
	"github.com/block/pg-sprite/pkg/statement"
)

// ErrShadowNotFound reports that no relation wears the shadow's name in the
// source schema: there is nothing to inspect or drop.
var ErrShadowNotFound = errors.New("shadow table not found")

// InspectShadow re-derives the BuiltShadow proof for a shadow an earlier
// build left behind, from the catalog and the gated statement st, in one
// bounded read transaction under SET LOCAL ROLE owner. It is the resume
// path: the caller compares the returned proof's whole Proof —
// fingerprints, both fidelity snapshots, and conversions — with its
// checkpoint before trusting the shadow, since the gated statement is not
// recoverable from the catalog and a snapshot re-read from the catalog
// records the table as it is now, not as the build left it. The statement
// is needed for the same reason: the catalog records a retyped column's
// new type, not the USING expression that made it, and the copy of that
// column must carry the expression; the caller proves st is the row's
// statement before passing it.
// What the catalog can prove, it proves here: the source still has the
// proven shape (ST-6), the shadow is a table owned by the source's owner
// (ST-5), and every source identity column the change kept on the shadow
// still draws its default from the source sequence there (D5) — a shadow
// whose default was stripped would silently insert nulls into its key. A
// missing shadow is ErrShadowNotFound.
func InspectShadow(ctx context.Context, pool *pgxpool.Pool, lock *dbconn.TableLockSession, target preflight.CopySwapTarget, st statement.Statement, opts Options) (BuiltShadow, error) {
	if target.Tree() {
		return BuiltShadow{}, fmt.Errorf("%w: %s.%s is the root of a partition tree, whose shadow InspectShadowTree inspects", preflight.ErrCopySwapProofMismatch, target.Schema(), target.Table())
	}
	return inspectShadowFor(ctx, pool, lock, target, st, opts)
}

// inspectShadowFor is InspectShadow and InspectShadowTree past the check
// that the proof is the kind each inspects.
func inspectShadowFor(ctx context.Context, pool *pgxpool.Pool, lock *dbconn.TableLockSession, target preflight.CopySwapTarget, st statement.Statement, opts Options) (BuiltShadow, error) {
	if err := opts.validate(); err != nil {
		return BuiltShadow{}, err
	}
	if err := checkProof(target); err != nil {
		return BuiltShadow{}, err
	}
	if err := requireTableLock(lock, target.Schema(), target.Table()); err != nil {
		return BuiltShadow{}, err
	}
	conversions, err := columnConversions(st, target)
	if err != nil {
		return BuiltShadow{}, err
	}
	ctx, stop := lock.Bind(ctx)
	defer stop()
	built, err := inspectShadow(ctx, pool, lock, target, conversions, opts)
	if err != nil {
		return BuiltShadow{}, lockLossCause(lock, err)
	}
	return built, nil
}

func inspectShadow(ctx context.Context, pool *pgxpool.Pool, lock *dbconn.TableLockSession, target preflight.CopySwapTarget, conversions map[string]string, opts Options) (BuiltShadow, error) {
	shadow := ShadowName(target.Schema(), target.Table())
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return BuiltShadow{}, fmt.Errorf("begin shadow inspection: %w", err)
	}
	defer func() {
		// Redundant safety closer: after a successful Commit this returns
		// the guaranteed ErrTxClosed; on a failure path the server aborts
		// the transaction with its session either way.
		_ = tx.Rollback(context.WithoutCancel(ctx))
	}()
	if err := setBuildSession(ctx, tx, target, opts); err != nil {
		return BuiltShadow{}, err
	}
	if err := confirmTableLock(ctx, tx, lock); err != nil {
		return BuiltShadow{}, err
	}
	// INV: ST-6
	if err := recheckShape(ctx, tx, target); err != nil {
		return BuiltShadow{}, fmt.Errorf("re-check copy-and-swap shape: %w", err)
	}
	oid, err := resolveRelation(ctx, tx, target.Schema(), target.Table())
	if err != nil {
		return BuiltShadow{}, err
	}
	fidelity, err := readFidelity(ctx, tx, oid)
	if err != nil {
		return BuiltShadow{}, err
	}
	// The live owner, not the proof's: the shadow was created under the
	// proof's owner, so an owner the source acquired since the proof is
	// shape drift and is refused like any other.
	shadowOID, tree, err := resolveInspectedShadow(ctx, tx, target, fidelity.Owner)
	if err != nil {
		return BuiltShadow{}, err
	}
	sourceModel, err := schemadiff.IntrospectTx(ctx, tx, target.Schema(), target.Table())
	if err != nil {
		return BuiltShadow{}, fmt.Errorf("introspect source %s.%s: %w", target.Schema(), target.Table(), err)
	}
	targetModel, err := schemadiff.IntrospectTx(ctx, tx, target.Schema(), shadow)
	if err != nil {
		return BuiltShadow{}, fmt.Errorf("introspect shadow %s.%s: %w", target.Schema(), shadow, err)
	}
	sourcePositions, err := readColumnPositions(ctx, tx, oid)
	if err != nil {
		return BuiltShadow{}, err
	}
	shadowPositions, err := readColumnPositions(ctx, tx, shadowOID)
	if err != nil {
		return BuiltShadow{}, err
	}
	identities, err := readIdentityColumns(ctx, tx, oid)
	if err != nil {
		return BuiltShadow{}, err
	}
	// A shadow that owns a sequence the source lacks would resume only to
	// stop at the swap; it is refused here as the build refuses it, and in
	// the same order against the handoff check below.
	owned, err := readSequenceOwnedColumns(ctx, tx, shadowOID)
	if err != nil {
		return BuiltShadow{}, err
	}
	if err := refuseNewSequenceColumns(target.Schema(), target.Table(), owned); err != nil {
		return BuiltShadow{}, err
	}
	// Only the identity columns the change kept on the shadow carry a
	// handoff; one the change dropped has no default to verify, and the
	// fingerprint comparison the caller makes is what tells a dropped
	// column apart from a tampered shadow.
	if err := verifyIdentityDefaults(ctx, tx, shadowOID, handoffIdentities(identities, targetModel)); err != nil {
		return BuiltShadow{}, err
	}
	shadowFidelity, err := readFidelity(ctx, tx, shadowOID)
	if err != nil {
		return BuiltShadow{}, err
	}
	// Read in the inspection's own transaction, so a catalog that moved
	// under a spelled name since the build makes a Proof that differs from
	// the checkpoint's, and the resume refuses as it would for any other
	// drift.
	carried := carryConversions(sourceModel, sourcePositions, shadowPositions, conversions)
	resolution, err := chunksql.ResolutionFingerprint(ctx, tx, target.Schema(), carried.conversions)
	if err != nil {
		return BuiltShadow{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return BuiltShadow{}, fmt.Errorf("commit shadow inspection: %w", err)
	}
	built, err := newBuiltShadow(target, shadow, oid, shadowOID, sourceModel, targetModel, identities, fidelity, shadowFidelity, carried, resolution)
	if err != nil {
		return BuiltShadow{}, err
	}
	built.tree = tree
	return built, nil
}

// resolveShadow returns the OID of the relation wearing the shadow's name,
// refusing anything that is not a plain table owned by the source's owner:
// such a relation is not a shadow this engine built, and neither inspection
// nor drop may treat it as one. No relation at all is ErrShadowNotFound.
func resolveShadow(ctx context.Context, tx pgx.Tx, schema, shadow, owner string) (uint32, error) {
	return resolveShadowKind(ctx, tx, schema, shadow, owner, relkindOrdinaryTable)
}

// resolveShadowKind is resolveShadow for a shadow of the given relkind: a
// plain table's shadow is a plain table, and a tree root's a partitioned
// table (shadowRelkind).
func resolveShadowKind(ctx context.Context, tx pgx.Tx, schema, shadow, owner, wantRelkind string) (uint32, error) {
	var oid uint32
	var relkind, relOwner string
	// INV: CO-9 — every catalog name is qualified, so a planted overload in a
	// searched schema cannot answer this read.
	err := tx.QueryRow(ctx, `
		SELECT c.oid, c.relkind::pg_catalog.text, pg_catalog.pg_get_userbyid(c.relowner)
		FROM pg_catalog.pg_class c
		JOIN pg_catalog.pg_namespace n ON n.oid OPERATOR(pg_catalog.=) c.relnamespace
		WHERE n.nspname OPERATOR(pg_catalog.=) $1 AND c.relname OPERATOR(pg_catalog.=) $2`, schema, shadow).Scan(&oid, &relkind, &relOwner)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, fmt.Errorf("%w: %s.%s", ErrShadowNotFound, schema, shadow)
	}
	if err != nil {
		return 0, fmt.Errorf("resolve shadow %s.%s: %w", schema, shadow, err)
	}
	if relkind != wantRelkind {
		// INV: ST-5
		return 0, refuse(CauseForeignRelation, nil, "%s.%s is a relation of kind %q, not a shadow table", schema, shadow, relkind)
	}
	if relOwner != owner {
		// INV: ST-5
		return 0, refuse(CauseForeignRelation, nil, "shadow %s.%s is owned by %s, source by %s", schema, shadow, relOwner, owner)
	}
	return oid, nil
}

// relkindOrdinaryTable is pg_class.relkind for a plain table, and
// relkindPartitionedTable for a partitioned one.
const (
	relkindOrdinaryTable    = "r"
	relkindPartitionedTable = "p"
)

// shadowRelkind is the relkind of the shadow a proof's build creates: a
// partitioned table for a tree root, a plain table otherwise.
func shadowRelkind(tree bool) string {
	if tree {
		return relkindPartitionedTable
	}
	return relkindOrdinaryTable
}
