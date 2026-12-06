package migrate

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/executor"
)

// StoppedRun is one read of the checkpoint row of a copy-and-swap run
// stopped on a table, the read a dry run's forecasts of that run share:
// [CheckCopySwapAcknowledgements], [AdmitStoppedRun], [AdmitCopySwapRoute],
// [AdmitCopySwapPreflight], and [ResumesStoppedRun] for an imperative
// statement, and [AdmitPlanStoppedRun] and [ResumesStoppedRun] for a
// desired-state plan. Each answers from the same row, so a row that
// finishes or is discarded between two of them cannot leave a plan whose
// admissions ran as a resume and whose route shows the current shape. The
// zero StoppedRun is a table with no stopped run, for a statement that
// names no table. The row is read without the table's lock, as [Run] reads
// it, and the run reads it again under the lock.
type StoppedRun struct {
	schema, table string
	run           stoppedRun
}

// ReadStoppedRun reads the checkpoint row of the resolved table
// schema.table once, for the forecasts [StoppedRun] names. An empty schema
// or table reads nothing and is no stopped run. A row the read cannot
// judge, because this role may not read the checkpoint store or the row is
// one this pg-sprite does not know, is a stopped run when the catalog shows
// what it left on the table; any other failed read is returned.
func ReadStoppedRun(ctx context.Context, pool *pgxpool.Pool, schema, table string) (StoppedRun, error) {
	run, err := findStoppedRun(ctx, pool, schema, table)
	if err != nil {
		return StoppedRun{}, err
	}
	return StoppedRun{schema: schema, table: table, run: run}, nil
}

// on returns the stopped run read for schema.table, refusing as an
// invariant violation one read for another table, which would forecast
// that table's run for this one.
func (s StoppedRun) on(schema, table string) (stoppedRun, error) {
	if s.schema != schema || s.table != table {
		return stoppedRun{}, fmt.Errorf("%w: the stopped run was read for %q.%q, not %q.%q",
			executor.ErrInvariantViolation, s.schema, s.table, schema, table)
	}
	return s.run, nil
}
