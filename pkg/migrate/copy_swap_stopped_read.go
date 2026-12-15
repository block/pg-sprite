package migrate

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/schemachange"
	"github.com/block/pg-sprite/pkg/statement"
)

// StoppedRun is one read of the checkpoint row of a copy-and-swap run
// stopped on a table, the read a dry run's forecasts of that run share:
// [CheckCopySwapAcknowledgements], [AdmitStoppedRun], [AdmitCopySwapRoute],
// [AdmitCopySwapPreflight], and [ResumesStoppedRun] for an imperative
// statement, and [AdmitPlanCopySwapPreflight], [AdmitPlanStoppedRun], and
// [ResumesStoppedRun] for a desired-state plan. Each answers from the same
// row, so a row that finishes or is discarded between two of them cannot
// leave a plan whose admissions ran as a resume and whose route forecasts
// a fresh run. The copy-and-swap preflight's measure of what a resumed run
// holds counts the same row too ([AdmitCopySwapPreflight],
// [AdmitPlanCopySwapPreflight]). The zero StoppedRun is a table with
// no stopped run, for a statement that names no table; a forecast handed it,
// or a read for another table, for a statement that names a table refuses
// it as an invariant violation. The row is read without the table's lock,
// as [Run] reads it, and the run reads it again under the lock.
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
// that table's run for this one, and the zero StoppedRun handed for a
// table, which no read of it returns.
func (s StoppedRun) on(schema, table string) (stoppedRun, error) {
	if s.schema != schema || s.table != table {
		if s.schema == "" && s.table == "" {
			return stoppedRun{}, fmt.Errorf("%w: no stopped run was read for %q.%q: the zero StoppedRun was handed in place of ReadStoppedRun's",
				executor.ErrInvariantViolation, schema, table)
		}
		return stoppedRun{}, fmt.Errorf("%w: the stopped run was read for %q.%q, not %q.%q",
			executor.ErrInvariantViolation, s.schema, s.table, schema, table)
	}
	return s.run, nil
}

// CheckpointReader returns the row s read, for a host that calls
// [schemachange.CheckCopySwap] itself, so its resume measure counts what
// that row records instead of reading it again: the row of a stopped run,
// and checkpoint.ErrNotFound when s found none. It refuses, as an
// invariant violation, s read for a table other than the resolved
// schema.table, or the zero StoppedRun.
func (s StoppedRun) CheckpointReader(schema, table string) (schemachange.CheckpointReader, error) {
	run, err := s.on(schema, table)
	if err != nil {
		return nil, err
	}
	return run, nil
}

// forStatement returns the stopped run read for st's table, refusing as an
// invariant violation a read taken for another table, or the zero
// StoppedRun handed for a statement that names one, as [StoppedRun.on]
// refuses them for a plan: either would forecast "nothing stopped" for a
// table whose run may be stopped. A statement that names no table takes
// any read, and an unqualified one is checked by table alone, since the
// read holds the schema the table resolved to.
func (s StoppedRun) forStatement(st statement.Statement) (stoppedRun, error) {
	if st.Table() == "" {
		return s.run, nil
	}
	if s.table != st.Table() || (st.Schema() != "" && s.schema != st.Schema()) {
		return stoppedRun{}, fmt.Errorf("%w: the stopped run was read for %q.%q, not for the table %s names",
			executor.ErrInvariantViolation, s.schema, s.table, qualified(st))
	}
	return s.run, nil
}
