package schemachange

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/preflight"
)

// errShapeOutdated marks a Discard refused, before anything was dropped,
// because the table under the name is no longer the one its shape was
// proven on (requireProvenSource).
var errShapeOutdated = errors.New("the table under the name changed after its shape was proven")

// tableStandsSQL reports whether an ordinary table bears the schema and
// table names given. Copy-and-swap runs only on ordinary tables, so a
// relation of any other kind under the name leaves the table gone, and
// the gone proof refuses that relation. Every catalog name is qualified
// (CO-9).
const tableStandsSQL = `
SELECT EXISTS (
	SELECT 1
	FROM pg_catalog.pg_class c
	JOIN pg_catalog.pg_namespace n ON n.oid OPERATOR(pg_catalog.=) c.relnamespace
	WHERE n.nspname OPERATOR(pg_catalog.=) $1
	  AND c.relname OPERATOR(pg_catalog.=) $2
	  AND c.relkind OPERATOR(pg_catalog.=) 'r'
)`

// TableStands reports whether an ordinary table bears the schema and
// table names given, the test DiscardByName proves the name by.
func TableStands(ctx context.Context, pool *pgxpool.Pool, schema, table string) (bool, error) {
	var stands bool
	if err := pool.QueryRow(ctx, tableStandsSQL, schema, table).Scan(&stands); err != nil {
		return false, fmt.Errorf("look up table %s.%s: %w", schema, table, err)
	}
	return stands, nil
}

// DiscardByName ends the stopped copy-and-swap run on schema.table
// without running the change, whether the table still stands or was
// dropped after the run stopped, proving the name itself: an ordinary
// table under it is proven with preflight.CheckPrivileges at
// TierCopyAndSwap and preflight.CheckCopySwapShape and discarded with
// Discard; no ordinary table under it is proven with
// preflight.CheckTableGone and discarded with DiscardGone. Both proofs
// ask for replication access first and, when the role lacks it (a
// *preflight.PrivilegeError), are taken again without it, so a role
// without it can still discard an offline run; a slot to drop under such
// a proof is then refused, before anything is dropped, with an error
// wrapping preflight.ErrCopySwapProofMismatch and that first
// PrivilegeError, which names the grant that gives the access.
//
// The proof is read before the table lock is taken, and the discard
// reads the name again under it. A table dropped or replaced between the
// two (Discard's cutover-relation-replaced), or a relation made under the
// name of a table since dropped (DiscardGone's preflight.ErrRelationExists),
// is met before anything is dropped, and the name is proven and discarded
// once more under the proof it now takes. A second change of the same
// kind is returned as it stands. The proof itself is read after the name
// is looked up, and a change between the two is not retried: a table
// dropped there fails the shape proof with preflight.ErrTableNotFound,
// and a table made under the name there is refused by the gone proof as
// preflight.ErrRelationExists, both before anything is dropped. A refusal of the proof itself, such as a
// relation that is not a table under the name (preflight.ErrRelationExists)
// or a shape copy-and-swap does not take, is returned as it stands, with
// the zero Discarded.
//
// Every other outcome, the Discarded and the error beside it, is
// Discard's or DiscardGone's, whichever made the last attempt; a pool or
// schema and table names that are empty are ErrInvariantViolation before
// anything is read.
func (r *Runner) DiscardByName(ctx context.Context, pool *pgxpool.Pool, schema, table string) (Discarded, error) {
	if pool == nil {
		return Discarded{}, fmt.Errorf("%w: a discard requires a pool", ErrInvariantViolation)
	}
	if schema == "" || table == "" {
		return Discarded{}, fmt.Errorf("%w: a discard by name requires the schema and the table", ErrInvariantViolation)
	}
	discarded, outdated, err := r.proveAndDiscard(ctx, pool, schema, table)
	if !outdated {
		return discarded, err
	}
	// The table appeared or disappeared after the proof, so the discard
	// dropped nothing; the name is proven once more as it now stands.
	discarded, _, err = r.proveAndDiscard(ctx, pool, schema, table)
	return discarded, err
}

// proveAndDiscard proves schema.table as it stands now and discards under
// that proof. outdated reports a discard that dropped nothing because the
// table appeared or disappeared after the proof.
func (r *Runner) proveAndDiscard(ctx context.Context, pool *pgxpool.Pool, schema, table string) (discarded Discarded, outdated bool, err error) {
	stands, err := TableStands(ctx, pool, schema, table)
	if err != nil {
		return Discarded{}, false, err
	}
	if stands {
		return r.discardStanding(ctx, pool, schema, table)
	}
	return r.discardDropped(ctx, pool, schema, table)
}

// discardStanding proves the shape of a table that stands and discards it
// with Discard.
func (r *Runner) discardStanding(ctx context.Context, pool *pgxpool.Pool, schema, table string) (Discarded, bool, error) {
	shape, replicationErr, err := proveDiscardShape(ctx, pool, schema, table)
	if err != nil {
		return Discarded{}, false, err
	}
	r.discardProven()
	discarded, err := r.Discard(ctx, pool, shape)
	outdated := discarded.Nothing() && errors.Is(err, errShapeOutdated)
	return discarded, outdated, withReplicationRefusal(err, replicationErr)
}

// discardDropped proves a table gone and discards it with DiscardGone.
func (r *Runner) discardDropped(ctx context.Context, pool *pgxpool.Pool, schema, table string) (Discarded, bool, error) {
	gone, err := preflight.CheckTableGone(ctx, pool, schema, table, true)
	var replicationErr error
	if _, ok := errors.AsType[*preflight.PrivilegeError](err); ok {
		replicationErr = err
		gone, err = preflight.CheckTableGone(ctx, pool, schema, table, false)
	}
	if err != nil {
		return Discarded{}, false, err
	}
	r.discardProven()
	discarded, err := r.DiscardGone(ctx, pool, gone)
	outdated := discarded.Nothing() && errors.Is(err, preflight.ErrRelationExists)
	return discarded, outdated, withReplicationRefusal(err, replicationErr)
}

// proveDiscardShape proves the table for the discard: the copy-and-swap
// privileges and shape, with no environment check, since a discard grows
// nothing. Replication access is proven when the role has it, since
// dropping a live run's slot needs it; a role without it can still discard
// an offline run, and the discard refuses a slot drop under a proof without
// it before dropping anything. replicationErr is the access check's
// refusal of the role's replication access, nil when the proof covers it.
func proveDiscardShape(ctx context.Context, pool *pgxpool.Pool, schema, table string) (shape preflight.CopySwapShape, replicationErr, err error) {
	role, err := preflight.CheckPrivileges(ctx, pool, schema, table,
		preflight.Requirement{Tier: preflight.TierCopyAndSwap, LogicalDecoding: true})
	if _, ok := errors.AsType[*preflight.PrivilegeError](err); ok {
		replicationErr = err
		role, err = preflight.CheckPrivileges(ctx, pool, schema, table,
			preflight.Requirement{Tier: preflight.TierCopyAndSwap})
	}
	if err != nil {
		return preflight.CopySwapShape{}, nil, err
	}
	shape, err = preflight.CheckCopySwapShape(ctx, pool, schema, table, role)
	if err != nil {
		return preflight.CopySwapShape{}, nil, err
	}
	return shape, replicationErr, nil
}

// withReplicationRefusal adds the access check's refusal of the role's
// replication access to a discard refused for a slot it could not drop
// under a proof without that access, so the error says which grant gives
// it.
func withReplicationRefusal(err, replicationErr error) error {
	if replicationErr == nil || !errors.Is(err, preflight.ErrCopySwapProofMismatch) {
		return err
	}
	return fmt.Errorf("%w: %w", err, replicationErr)
}

// discardProven runs the test hook set between a discard's proof and its
// table lock, if any.
func (r *Runner) discardProven() {
	if r.afterDiscardProof != nil {
		r.afterDiscardProof()
	}
}
