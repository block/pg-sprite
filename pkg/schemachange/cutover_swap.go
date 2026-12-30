package schemachange

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/executor"
)

// swapOnce is one attempt at the swap transaction: lock, confirm the write
// fence when the caller requires it, drain, re-check the shape, re-gate,
// compare the keys a live pass left for the swap, rename, hand off,
// recheck, read the WAL position, commit. Any error leaves the transaction
// rolled back on the server unless the client stopped hearing from it,
// which the caller resolves by following the backend returned here to its
// exit and then inspecting the catalog. The backend is zero when the
// attempt ended before its transaction ran a statement.
//
// The transaction is READ COMMITTED whatever the server or role
// configures, so every statement after the lock reads what committed
// before it: the shape re-check, the re-gated checklist, and the drain's
// completion reads are only as fresh as the lock under a snapshot taken
// after it, and a REPEATABLE READ snapshot is taken by the first
// statement, before the lock is granted. The drain's post-write
// resolution check also needs a fresh snapshot to see a catalog change
// its writes resolved through (CO-9).
func swapOnce(ctx context.Context, pool *pgxpool.Pool, lock *dbconn.TableLockSession, ready CutoverReady, drain DrainFunc, opts CutoverOptions) (SwappedTable, swapBackend, error) {
	built := ready.built
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted, AccessMode: pgx.ReadWrite})
	if err != nil {
		return SwappedTable{}, swapBackend{}, fmt.Errorf("begin cutover: %w", err)
	}
	defer func() {
		// Redundant safety closer: after a successful Commit this returns
		// the guaranteed ErrTxClosed; on a failure path the server aborts
		// the transaction with its session either way.
		// INV: LK-2 — bounded, so a stalled network cannot hold the caller
		// past its stop.
		_ = dbconn.RollbackBounded(ctx, tx)
	}()
	backend, err := readSwapBackend(ctx, tx)
	if err != nil {
		return SwappedTable{}, swapBackend{}, err
	}
	swapped, err := swapInTx(ctx, tx, lock, ready, drain, opts)
	if err != nil {
		return SwappedTable{}, backend, err
	}
	if err := tx.Commit(ctx); err != nil {
		// The attempt's table is returned with the commit's error: when
		// the client never heard the answer, the catalog may yet say the
		// swap committed, and the compare this attempt ran is then the
		// committed swap's.
		return swapped, backend, commitFailure(fmt.Errorf("commit cutover of %s.%s: %w", built.Schema(), built.SourceTable(), err))
	}
	return swapped, backend, nil
}

// commitUnansweredError marks a failed COMMIT the server did not answer
// with a rollback: the swap may have committed, so its outcome is read from
// the catalog rather than inferred (LK-4).
type commitUnansweredError struct{ err error }

func (e *commitUnansweredError) Error() string { return e.err.Error() }

func (e *commitUnansweredError) Unwrap() error { return e.err }

// commitFailure classifies a failed COMMIT of the swap. It is a known
// rollback only when the server answered: pgx reports the ROLLBACK the
// server sent for an aborted transaction as pgx.ErrTxCommitRollback, and a
// deferred check that failed at COMMIT comes back as a *pgconn.PgError of
// severity ERROR. Every other failure, a lost connection, a shutdown code,
// a session-ending FATAL or PANIC, or statement_completion_unknown among
// them, and any error shape a driver, pooler, or proxy may produce that is
// not one of those two, is marked unanswered, so an error this package
// does not recognise is never reported as a rollback.
func commitFailure(err error) error {
	if commitAnswered(err) {
		return err
	}
	return &commitUnansweredError{err: err}
}

// codeStatementCompletionUnknown is the SQLSTATE PostgreSQL defines for a
// statement whose completion is unknown, whatever its severity.
const codeStatementCompletionUnknown = "40003"

// severityError is the unlocalized severity of an error that ended the
// statement and left the session open. FATAL and PANIC end the session,
// which says it went away rather than that it answered the COMMIT.
const severityError = "ERROR"

// commitAnswered reports whether the server answered a COMMIT with a
// rollback: pgx.ErrTxCommitRollback, or a *pgconn.PgError of severity
// ERROR whose code says neither that the connection ended nor that the
// statement's completion is unknown.
func commitAnswered(err error) bool {
	if errors.Is(err, pgx.ErrTxCommitRollback) {
		return true
	}
	pgErr, ok := errors.AsType[*pgconn.PgError](err)
	if !ok {
		return false
	}
	if pgErr.SeverityUnlocalized != severityError {
		return false
	}
	if pgErr.Code == codeStatementCompletionUnknown {
		return false
	}
	return !connectionEndedCode(pgErr.Code)
}

// swapInTx runs every statement of the swap inside the open transaction,
// up to but not including COMMIT.
func swapInTx(ctx context.Context, tx pgx.Tx, lock *dbconn.TableLockSession, ready CutoverReady, drain DrainFunc, opts CutoverOptions) (SwappedTable, error) {
	built := ready.built
	if err := setGateSession(ctx, tx, built, opts.Options); err != nil {
		return SwappedTable{}, err
	}
	if err := confirmTableLock(ctx, tx, lock); err != nil {
		return SwappedTable{}, err
	}
	// INV: LK-2 — a swap whose commit would wait for a missing synchronous
	// standby is refused before the lock: no server timeout ends the commit's
	// wait, a cancel ends it only once the commit already stands, and the
	// lock would block the source's reads meanwhile.
	if err := executor.RefuseCommitWaitingOnMissingStandby(ctx, tx); err != nil {
		return SwappedTable{}, err
	}
	if err := lockForSwap(ctx, tx, built); err != nil {
		return SwappedTable{}, err
	}
	// A quiesced proof is only as good as the fence that kept the source
	// quiet; a live proof is finished by the drain instead.
	// INV: CO-1
	if opts.requireWriteFence && !ready.live() {
		if err := confirmWriteFence(ctx, tx, built); err != nil {
			return SwappedTable{}, err
		}
	}
	if drain != nil {
		if err := drain(ctx, tx); err != nil {
			return SwappedTable{}, fmt.Errorf("drain captured changes into %s.%s: %w", built.Schema(), built.ShadowTable(), err)
		}
	}
	// Only this lock keeps a new view, foreign key, trigger, or publication
	// from attaching to the source, so only a check under it can promise
	// the rename strands nothing. Any check run earlier is advisory.
	// INV: RF-2
	if err := recheckSwapShape(ctx, tx, built); err != nil {
		return SwappedTable{}, fmt.Errorf("re-check copy-and-swap shape under the swap lock: %w", err)
	}
	// The pairing the swap renames by is the one read under this lock, not
	// the gate's earlier read: the checklist refuses any drift in between,
	// so when it passes the two agree, and the lock makes this one final.
	// For a tree it re-reads the partitions too, so a partition maintenance
	// that ran since the gate stops the swap here, under the lock (P5).
	fresh, err := regate(ctx, tx, ready)
	if err != nil {
		return SwappedTable{}, err
	}
	// The keys a live pass could not judge are compared here, where
	// nothing can change them: after the drain, on the relations the
	// checklist just confirmed, before any name moves.
	// INV: CO-1
	carried, err := compareCarried(ctx, tx, fresh, opts.clock())
	if err != nil {
		return SwappedTable{}, err
	}
	if err := renameForSwap(ctx, tx, fresh); err != nil {
		return SwappedTable{}, err
	}
	// A tree's partitions and their indexes are renamed after the roots,
	// so the live tree's partitions wear the names the source's wore; a
	// plain table has none to rename (P8).
	if err := fresh.partitions.apply(ctx, tx); err != nil {
		return SwappedTable{}, err
	}
	identities, err := handOffSequences(ctx, tx, fresh)
	if err != nil {
		return SwappedTable{}, err
	}
	if err := confirmSwap(ctx, tx, fresh, identities); err != nil {
		return SwappedTable{}, err
	}
	if err := fresh.partitions.confirm(ctx, tx); err != nil {
		return SwappedTable{}, err
	}
	position, err := readSwapPosition(ctx, tx)
	if err != nil {
		return SwappedTable{}, err
	}
	swapped := newSwappedTable(fresh, identities, carried, 0)
	swapped.swapPosition = position
	return swapped, nil
}

// lockForSwap takes ACCESS EXCLUSIVE on the source and the shadow in one
// statement, bounded by the transaction's lock_timeout (LK-2). The source
// lock excludes every reader and writer for the rest of the transaction;
// the shadow lock excludes a straggling copier or applier connection.
func lockForSwap(ctx context.Context, tx pgx.Tx, built BuiltShadow) error {
	source := pgx.Identifier{built.Schema(), built.SourceTable()}.Sanitize()
	shadow := pgx.Identifier{built.Schema(), built.ShadowTable()}.Sanitize()
	// INV: LK-2
	if _, err := tx.Exec(ctx, "LOCK TABLE "+source+", "+shadow+" IN ACCESS EXCLUSIVE MODE"); err != nil {
		return fmt.Errorf("lock %s.%s for cutover: %w", built.Schema(), built.SourceTable(), err)
	}
	return nil
}

// renameForSwap performs the D8 rename sequence: every source dependent to
// its derived _old name, the source to its _old name, the shadow to the
// source's name, and each paired shadow dependent to the name its source
// partner just gave up. ALTER INDEX … RENAME carries a backing constraint's
// name with the index. An unpaired shadow dependent keeps its
// shadow-derived name; an unpaired source dependent ends with the old table.
func renameForSwap(ctx context.Context, tx pgx.Tx, ready CutoverReady) error {
	built := ready.built
	schema, source := built.Schema(), built.SourceTable()
	for _, name := range ready.indexes.sourceNames() {
		if err := renameIndex(ctx, tx, schema, name, OldDependentName(schema, source, name)); err != nil {
			return err
		}
	}
	for _, s := range ready.sourceStatistics {
		if err := renameStatistics(ctx, tx, s.schema, s.name, OldDependentName(schema, source, s.name)); err != nil {
			return err
		}
	}
	for _, id := range built.IdentityColumns() {
		if err := renameSequence(ctx, tx, id.SequenceSchema, id.SequenceName, OldDependentName(schema, source, id.SequenceName)); err != nil {
			return err
		}
	}
	if err := renameTable(ctx, tx, schema, source, OldName(schema, source)); err != nil {
		return err
	}
	if err := renameTable(ctx, tx, schema, built.ShadowTable(), source); err != nil {
		return err
	}
	for _, pair := range ready.indexes.Pairs {
		if err := renameIndex(ctx, tx, schema, pair.ShadowName, pair.SourceName); err != nil {
			return err
		}
	}
	for _, pair := range ready.statistics.Pairs {
		if pair.Schema != schema {
			if err := moveStatistics(ctx, tx, schema, pair.ShadowName, pair.Schema); err != nil {
				return err
			}
		}
		if err := renameStatistics(ctx, tx, pair.Schema, pair.ShadowName, pair.SourceName); err != nil {
			return err
		}
	}
	return nil
}

func renameTable(ctx context.Context, tx pgx.Tx, schema, from, to string) error {
	sql := "ALTER TABLE " + pgx.Identifier{schema, from}.Sanitize() + " RENAME TO " + pgx.Identifier{to}.Sanitize()
	if _, err := tx.Exec(ctx, sql); err != nil {
		return fmt.Errorf("rename table %s.%s to %s: %w", schema, from, to, err)
	}
	return nil
}

func renameIndex(ctx context.Context, tx pgx.Tx, schema, from, to string) error {
	sql := "ALTER INDEX " + pgx.Identifier{schema, from}.Sanitize() + " RENAME TO " + pgx.Identifier{to}.Sanitize()
	if _, err := tx.Exec(ctx, sql); err != nil {
		return fmt.Errorf("rename index %s.%s to %s: %w", schema, from, to, err)
	}
	return nil
}

func renameStatistics(ctx context.Context, tx pgx.Tx, schema, from, to string) error {
	sql := "ALTER STATISTICS " + pgx.Identifier{schema, from}.Sanitize() + " RENAME TO " + pgx.Identifier{to}.Sanitize()
	if _, err := tx.Exec(ctx, sql); err != nil {
		return fmt.Errorf("rename statistics %s.%s to %s: %w", schema, from, to, err)
	}
	return nil
}

// moveStatistics moves a shadow extended-statistics object out of the
// table's schema, where LIKE created it, into the schema of the source
// object it takes over, before the rename gives it that object's name:
// ALTER STATISTICS … RENAME keeps an object in its schema.
func moveStatistics(ctx context.Context, tx pgx.Tx, schema, name, to string) error {
	sql := "ALTER STATISTICS " + pgx.Identifier{schema, name}.Sanitize() + " SET SCHEMA " + pgx.Identifier{to}.Sanitize()
	if _, err := tx.Exec(ctx, sql); err != nil {
		return fmt.Errorf("move statistics %s.%s to schema %s: %w", schema, name, to, err)
	}
	return nil
}

func renameSequence(ctx context.Context, tx pgx.Tx, schema, from, to string) error {
	sql := "ALTER SEQUENCE " + pgx.Identifier{schema, from}.Sanitize() + " RENAME TO " + pgx.Identifier{to}.Sanitize()
	if _, err := tx.Exec(ctx, sql); err != nil {
		return fmt.Errorf("rename sequence %s.%s to %s: %w", schema, from, to, err)
	}
	return nil
}
