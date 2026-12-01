package migrate

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/statement"
	"github.com/block/pg-sprite/pkg/verdict"
)

// AdmitDetachPartition is the catalog half of the admission of a DETACH
// PARTITION ... CONCURRENTLY step, for steps [AdmitRoutedSteps] admitted: a
// concurrent detach from a table that has a DEFAULT partition, which
// PostgreSQL rejects, is refused from the live catalog on pool, as [Run]
// refuses it before any step executes. Every other step is admitted. The
// verdict, the boolean, and the error mean what they mean for
// [AdmitRoutedSteps].
func AdmitDetachPartition(ctx context.Context, pool *pgxpool.Pool, st statement.Statement, schema string, steps []string) (verdict.Verdict, bool, error) {
	return admitRouted(st, schema, steps, func(steps []string) error {
		for _, sql := range steps {
			if err := executor.AdmitDetachPartition(ctx, pool, sql); err != nil {
				return err
			}
		}
		return nil
	})
}

// PreviewDetachPartition is the dry run's reading of what a DETACH
// PARTITION ... CONCURRENTLY step [Run] executes finds before it runs
// anything (executor.PreviewDetachPartition), for steps
// [AdmitDetachPartition] admitted on the table schema.table under the
// brief budget b. It returns the steps the run executes: a partition left
// detach-pending is finished with its DETACH PARTITION ... FINALIZE in
// place of the statement. While another partition of the table is
// detach-pending the run fails before anything executes, and so does the
// preview: it returns the failed verdict [Run] returns, code
// partition-detach-pending, with its error. A partition already a table of
// its own leaves the steps unchanged. Every other step is returned as it
// is.
func PreviewDetachPartition(ctx context.Context, pool *pgxpool.Pool, st statement.Statement, schema, table string,
	steps []string, b executor.Budget) ([]string, verdict.Verdict, error) {
	runs := slices.Clone(steps)
	for i, sql := range steps {
		finalize, err := executor.PreviewDetachPartition(ctx, pool, schema, table, sql, b)
		if errors.Is(err, executor.ErrPartitionDetachPending) {
			v, runErr := detachPendingVerdict(st, schema, steps, i, err)
			return nil, v, runErr
		}
		if err != nil {
			return nil, verdict.Verdict{}, fmt.Errorf("preview detach on %s.%s: %w", schema, table, err)
		}
		if finalize != "" {
			runs[i] = finalize
		}
	}
	return runs, verdict.Verdict{}, nil
}

// detachPendingVerdict is the failed verdict [Run] returns, with its error,
// when step i of steps stops on another partition's pending detach before
// anything executes: the step is reported as [Run] reports it, with the
// statement and its steps qualified by schema as [Run] qualifies them.
func detachPendingVerdict(st statement.Statement, schema string, steps []string, i int, err error) (verdict.Verdict, error) {
	target := st
	if st.Schema() == "" && st.Table() != "" {
		resolved, resolveErr := resolveForVerdict(st, schema)
		if resolveErr != nil {
			return verdict.Verdict{}, resolveErr
		}
		target = resolved
		qualifiedSteps, qualifyErr := qualifySteps(steps, schema)
		if qualifyErr != nil {
			return verdict.Verdict{}, qualifyErr
		}
		steps = qualifiedSteps
	}
	stepErr := &executor.SequenceStepError{
		Step:  i + 1,
		Total: len(steps),
		Kind:  executor.StepDetachPartition,
		SQL:   steps[i],
		Err:   err,
	}
	return failureVerdict(target, stepErr, executor.SequenceReport{}, false),
		fmt.Errorf("preview schema change on %s: %w", qualified(target), stepErr)
}

// describeDetach sets the executed verdict's detail for a run whose steps
// detached a partition concurrently, and leaves v unchanged when none did.
// A step that found the partition already detached ran nothing, so v
// reports AlreadyDetached and no executed SQL: a DETACH PARTITION is the
// only step of its sequence.
func describeDetach(v *verdict.Verdict, rep executor.SequenceReport, b executor.Budget) {
	for _, step := range rep.Steps {
		if step.Kind != executor.StepDetachPartition {
			continue
		}
		if step.AlreadyDetached {
			v.AlreadyDetached = true
			v.ExecutedSQL = nil
			v.Detail = "the named partition is already a table of its own with exactly the table's columns, so nothing ran; " +
				"the catalog keeps no record of a finished detach, so pg-sprite cannot tell whether this table was ever the " +
				"table's partition, only that it is not one now"
			return
		}
		if step.FinishedPendingDetach {
			v.Detail = fmt.Sprintf("the partition was left detach-pending by an earlier run; pg-sprite finished the detach "+
				"with DETACH PARTITION ... FINALIZE within budgets (lock %s, statement %s)",
				b.LockTimeout, b.StatementTimeout)
			return
		}
		v.Detail = fmt.Sprintf("detached the partition concurrently within budgets (lock %s, statement %s): reads and "+
			"writes of the table's other partitions kept running, and the partition is now a table of its own",
			b.LockTimeout, b.StatementTimeout)
		return
	}
}
