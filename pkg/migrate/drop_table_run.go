package migrate

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/router"
	"github.com/block/pg-sprite/pkg/verdict"
)

// RunDropTable drops the table req names when [PreviewDropTable] says a run
// of req drops it now, through executor.ExecuteDropTable, which locks the
// table, reads it again, and drops it without CASCADE only while it still
// has the definition the pin identifies. It ends in exactly one verdict:
//
//   - refused (verdict.ErrRefused at the CLI, exit 2) when a gate refuses:
//     destructive-change without both acknowledgements,
//     plan-fingerprint-mismatch when the table changed since the review,
//     insufficient-privileges, or the lock budget, with the session that
//     held the table when the wait outside the lock queue ran out;
//   - failed, with the error returned, when the table cannot be dropped
//     whatever the flags, read before the lock or under it, with the
//     executor's code and sentinel (table-not-found,
//     dropped-object-drift, dropped-object-has-descendants,
//     dropped-table-has-parent, dropped-table-has-dependents), and for
//     any other failure of the drop, commit-outcome-unknown among them;
//   - executed natively when the drop committed.
//
// The run takes its acknowledgements on req, never on opts: opts carrying
// one is rejected with that acknowledgement's sentinel, as [RunDesired]
// rejects it. The drop runs under opts.Budget.Brief and opts.Retry, and
// reports its progress to opts.Progress when it is set. With
// Options.RunLock set, it holds that lock for the whole call, as Run does.
func RunDropTable(ctx context.Context, pool *pgxpool.Pool, req DropTableRequest, opts Options) (verdict.Verdict, error) {
	if err := rejectDesiredAcks(opts); err != nil {
		return verdict.Verdict{}, fmt.Errorf("a reviewed table drop takes its acknowledgements on the request: %w", err)
	}
	if err := checkDropTableRequest(req); err != nil {
		return verdict.Verdict{}, err
	}
	return holdRunLock(ctx, pool, opts,
		func(e *dbconn.RunLockHeldError) verdict.Verdict {
			return runLockHeldVerdict("DROP TABLE "+pgx.Identifier{req.Schema, req.Table}.Sanitize(), req.Schema+"."+req.Table, e)
		},
		runLockLostVerdict,
		func(ctx context.Context, _ *dbconn.RunLockSession) (verdict.Verdict, error) {
			return runDropTable(ctx, pool, req, opts)
		})
}

// runDropTable is RunDropTable once its request is checked, under the run
// lock when Options.RunLock is set.
func runDropTable(ctx context.Context, pool *pgxpool.Pool, req DropTableRequest, opts Options) (verdict.Verdict, error) {
	// INV: ST-2 — a stopped copy-and-swap run on the table, or on the table
	// whose shadow or retained source it is, refuses the drop, which would
	// orphan the run's shadow, checkpoint row, and slot or write fence.
	stopped, err := findDropStoppedRun(ctx, pool, req.Schema, req.Table)
	if err != nil {
		return verdict.Verdict{}, err
	}
	p, err := previewDropTable(ctx, pool, req, stopped)
	if err != nil {
		return verdict.Verdict{}, err
	}
	v := verdict.Verdict{Statement: p.Statement, Table: p.Qualified()}
	if p.blocked != nil {
		// The verdict states the error, so the CLI's error line points at
		// the verdict rather than printing it again.
		blocked := fmt.Errorf("%w: %s", p.blocked, p.Detail)
		v.Outcome, v.Code, v.Detail = verdict.OutcomeFailed, string(p.Code), blocked.Error()
		return v, fmt.Errorf("drop table %s: %w", p.Qualified(), blocked)
	}
	if p.Disposition != router.DispositionExecute {
		v.Detail = p.Detail
		v.WritesBlocked = p.stopped.fenced
		return v.WithRefusal(p.refusal), nil
	}
	v.AllowedDestructive = true
	opts.audit().Warn("reviewed table drop acknowledged; the table and every row in it will be dropped",
		"schema", p.Schema, "table", p.Table, "fingerprint", p.Fingerprint)
	b := opts.Budget.Brief
	if opts.Progress != nil {
		err = executor.ExecuteDropTableWithProgress(ctx, pool, p.Schema, p.Table, p.Definition, b, opts.Retry, opts.Progress)
	} else {
		err = executor.ExecuteDropTable(ctx, pool, p.Schema, p.Table, p.Definition, b, opts.Retry)
	}
	if err == nil {
		v.Outcome = verdict.OutcomeExecuted
		v.Detail = fmt.Sprintf("dropped without CASCADE in one transaction within budgets (lock %s, statement %s), "+
			"after reading the table again under its lock and finding the reviewed definition; its rows are gone",
			b.LockTimeout, b.StatementTimeout)
		return v, nil
	}
	if refused, ok := dropTableBudgetRefusal(v, err); ok {
		return refused, nil
	}
	return WithServerError(dropTableFailure(v, err), err), fmt.Errorf("drop table %s: %w", p.Qualified(), err)
}

// dropTableBudgetRefusal is the refusal for a drop that never got the
// table's lock: the wait outside the lock queue ran out with a session
// still holding the table, or every bounded attempt ran out of the lock
// budget. Nothing was dropped, and the same run drops the table once the
// table is quiet, as an --alter statement refused by its lock budget runs.
func dropTableBudgetRefusal(v verdict.Verdict, err error) (verdict.Verdict, bool) {
	if holderErr, ok := errors.AsType[*executor.LingeringHolderError](err); ok {
		v.Detail = holderErr.Error() + "; nothing was dropped, and the same run drops the table once no transaction holds a conflicting lock on it"
		v.LockHolder = lockHolder(err)
		return v.WithRefusal(budgetExceededRefusal().WithCause(verdict.CauseLockBudget)), true
	}
	budgetErr, ok := errors.AsType[*executor.BudgetError](err)
	if !ok || budgetErr.Cause != executor.CauseLock {
		return verdict.Verdict{}, false
	}
	v.Attempts = budgetErr.Attempts
	v.Detail = fmt.Sprintf("the lock was not granted within the %s lock budget on any of %d bounded attempts; nothing was dropped",
		budgetErr.Budget, budgetErr.Attempts)
	return v.WithRefusal(budgetExceededRefusal().WithCause(verdict.CauseLockBudget)), true
}

// dropTableFailure is the failed verdict for a drop the executor refused
// or that failed: its outcome code, and a detail that says whether the
// table may be gone.
func dropTableFailure(v verdict.Verdict, err error) verdict.Verdict {
	v.Outcome = verdict.OutcomeFailed
	v.Code = string(executor.OutcomeCode(err))
	if errors.As(err, new(*executor.CommitOutcomeUnknownError)) {
		v.Detail = fmt.Sprintf("outcome unknown: the COMMIT did not return success, so whether %s was dropped "+
			"cannot be established from the client — inspect the catalog before retrying", v.Table)
		return v
	}
	v.Detail = fmt.Sprintf("the drop did not commit and nothing was dropped: %v", err)
	return v
}
