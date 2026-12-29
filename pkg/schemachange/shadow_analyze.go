package schemachange

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/dbconn"
)

// ShadowStatistics is the outcome of the ANALYZE a run makes of its
// shadow before the swap. A shadow is a new relation with no planner
// statistics of its own, and the swap moves its OID under the source's
// name, so whatever ANALYZE leaves in pg_class.reltuples, pg_statistic,
// and pg_statistic_ext_data for the shadow is what the planner finds for
// the table the moment the swap commits. Without it the table carries no
// statistics until autovacuum's change threshold trips, which on a table
// with autovacuum off is never.
type ShadowStatistics struct {
	// Analyzed reports that the ANALYZE committed.
	Analyzed bool
	// Err is why it did not; nil when Analyzed.
	Err error
}

// analyzeShadowStatistics runs analyzeShadow and records its outcome. An
// ANALYZE that ran out of its budgets or that the server rejected does not
// stop the run: the shadow's rows are verified and the swap is as correct
// without statistics as with them, so the outcome rides on Result for the
// caller to report. A failure the run cannot go on from is returned
// instead (analyzeStopsRun), so the run stops on the ANALYZE's own cause.
func (r *Runner) analyzeShadowStatistics(ctx context.Context, pool *pgxpool.Pool, lock *dbconn.TableLockSession, state *runState) error {
	err := analyzeShadow(ctx, pool, lock, state.built, r.opts.Shadow)
	if err == nil {
		state.statistics = &ShadowStatistics{Analyzed: true}
		return nil
	}
	if analyzeStopsRun(ctx, lock.Err(), err) {
		return err
	}
	state.statistics = &ShadowStatistics{Err: err}
	return nil
}

// analyzeStopsRun reports whether the ANALYZE failed for a cause the run
// cannot go on from: a refusal — the table lock unconfirmed or held
// elsewhere, or the shadow replaced under its name — a lost table lock
// (lockErr), or the run's context ended. Every one of these would stop the
// next step too; returning it here keeps the ANALYZE's own diagnosis.
func analyzeStopsRun(ctx context.Context, lockErr, err error) bool {
	if _, ok := errors.AsType[*RefusalError](err); ok {
		return true
	}
	if lockErr != nil {
		return true
	}
	return ctx.Err() != nil
}

// finishedSwapStatistics reports the planner statistics of the table an
// earlier run swapped in, for a run that only finishes that swap and so
// made no ANALYZE of its own. The table is the relation proven as the
// shadow, now under the source's name. A table that has never been
// analyzed or vacuumed (reltuples -1) is reported as not analyzed, so the
// caller names the ANALYZE to run; one that has been is nil, since this
// run cannot say who analyzed it. A read that fails is reported as not
// analyzed too: telling the operator to run an ANALYZE the table may not
// need costs a sample, and the reverse leaves it without statistics.
func finishedSwapStatistics(ctx context.Context, db dbconn.RowQuerier, relation uint32) *ShadowStatistics {
	var reltuples float64
	err := db.QueryRow(ctx, `
		SELECT c.reltuples
		FROM pg_catalog.pg_class c
		WHERE c.oid OPERATOR(pg_catalog.=) $1`, relation).Scan(&reltuples)
	switch {
	case err != nil:
		return &ShadowStatistics{Err: fmt.Errorf("read the statistics of relation %d: %w", relation, err)}
	case reltuples < 0:
		return &ShadowStatistics{Err: fmt.Errorf("relation %d has never been analyzed", relation)}
	default:
		return nil
	}
}

// analyzeShadow runs a whole-table ANALYZE of the built shadow, in one
// transaction under the shadow options' budgets, as the owner, and only
// while the caller holds the table lock. The whole table is analyzed so
// expression indexes and extended statistics objects, which the server
// computes only from a whole-table sample, are covered too; the per-column
// and extended statistics targets the build carried over are already on
// the shadow, so the sample is sized as the source's would be.
//
// ANALYZE takes SHARE UPDATE EXCLUSIVE on the shadow alone, which the
// copier's and the applier's ACCESS SHARE and ROW EXCLUSIVE do not
// conflict with, and touches nothing of the source, so a live run's
// catch-up keeps applying the stream and a quiesced run's write fence
// stays as it was. The lock is taken explicitly first, under the
// transaction's lock_timeout, so the OID read after it is the relation
// the ANALYZE then samples: once locked, the shadow cannot be renamed or
// replaced under its name.
func analyzeShadow(ctx context.Context, pool *pgxpool.Pool, lock *dbconn.TableLockSession, built BuiltShadow, opts Options) error {
	ctx, stop := lock.Bind(ctx)
	defer stop()
	schema, shadow := built.Schema(), built.ShadowTable()
	name := pgx.Identifier{schema, shadow}.Sanitize()
	tx, err := pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin analyze of shadow %s.%s: %w", schema, shadow, err)
	}
	defer func() {
		// Redundant safety closer: after a successful Commit this returns
		// the guaranteed ErrTxClosed; on a failure path the server aborts
		// the transaction with its session either way.
		// INV: LK-2 — bounded, so a stalled network cannot hold the caller
		// past its stop.
		_ = dbconn.RollbackBounded(ctx, tx)
	}()
	// INV: LK-2 — the ANALYZE waits on a conflicting lock no longer than
	// the lock budget and runs no longer than the statement budget.
	if err := setGateSession(ctx, tx, built, opts); err != nil {
		return err
	}
	// INV: LK-1
	if err := confirmTableLock(ctx, tx, lock); err != nil {
		return lockLossCause(lock, err)
	}
	if _, err := tx.Exec(ctx, "LOCK TABLE "+name+" IN SHARE UPDATE EXCLUSIVE MODE"); err != nil {
		return fmt.Errorf("lock shadow %s.%s for analyze: %w", schema, shadow, err)
	}
	oid, err := resolveRelation(ctx, tx, schema, shadow)
	if err != nil {
		return err
	}
	// INV: ST-6
	if oid != built.ShadowOID() {
		return refuse(CauseRelationReplaced, nil, "shadow %s.%s is relation %d, the build proved %d", schema, shadow, oid, built.ShadowOID())
	}
	if _, err := tx.Exec(ctx, "ANALYZE "+name); err != nil {
		return fmt.Errorf("analyze shadow %s.%s: %w", schema, shadow, err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit analyze of shadow %s.%s: %w", schema, shadow, err)
	}
	return nil
}
