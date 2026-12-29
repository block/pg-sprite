package migrate

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/router"
	"github.com/block/pg-sprite/pkg/statement"
	"github.com/block/pg-sprite/pkg/verdict"
)

// errAdmissionSchemaUnknown is returned when an unqualified statement is
// admitted without the schema its table resolved to.
var errAdmissionSchemaUnknown = errors.New("an unqualified statement needs the schema its table resolved to")

// AdmitRoutedSteps runs the sequence executor's static admission over the
// steps a dry run would execute for st, and returns the refusal verdict [Run]
// ends in when that admission refuses the same steps. It is how a dry run
// learns a refusal that is decided from the statement's shape alone — an
// unnamed or IF NOT EXISTS index build, a DETACH PARTITION substituted to its
// unsupported concurrent form — instead of reporting a plan the apply turns
// down. The verdict is the apply's only when admission is the apply's first
// refusal: the checks that need live facts — the size guard, the
// partitioned-parent and privilege preflights — run before admission in
// [Run] and are not part of this function, so a dry run does not claim them.
//
// The boolean is false when every step is admitted. A non-nil error is not a
// refusal: the steps could not be parsed, or admission failed for a reason
// outside the refusal contract, exactly where [Run] would return an
// operational error.
//
// schema is the schema st's table resolved to on the session's search_path,
// as the dry run's live facts read it. [Run] resolves an unqualified table
// before its executor admits the steps, so an unqualified st has its steps
// qualified with schema before admission, and its refusal names the table
// and statement the way [Run]'s does: the table in schema, and the statement
// re-emitted qualified. A qualified st ignores schema.
func AdmitRoutedSteps(st statement.Statement, schema string, steps []string) (verdict.Verdict, bool, error) {
	return admitRouted(st, schema, steps, executor.AdmitSequenceShape)
}

// AdmitPartitionedIndexRequest is [AdmitRoutedSteps] for a statement routed
// to the partitioned index build, whose one step is the CREATE INDEX itself:
// it runs the build's own static admission, so an unnamed or IF NOT EXISTS
// index is refused in the dry run as it is in the run.
func AdmitPartitionedIndexRequest(st statement.Statement, schema string, steps []string) (verdict.Verdict, bool, error) {
	return admitRouted(st, schema, steps, func(steps []string) error {
		if len(steps) != 1 {
			return fmt.Errorf("%w: the partitioned index build runs one statement, got %d", executor.ErrInvariantViolation, len(steps))
		}
		return executor.AdmitPartitionedIndexShape(steps[0])
	})
}

// AdmitPartitionedUniqueIndex is the catalog half of the partitioned index
// build's admission, for a statement [AdmitPartitionedIndexRequest] admitted:
// a unique index whose plain key columns do not contain the partition key of
// the target and of every sub-partitioned partition is refused, read from the
// live catalog on pool, as the build refuses it under its table lock before
// it creates anything. A host that plans through the library calls it with a
// pool from pkg/dbconn to learn that refusal without running the build. The
// verdict, the boolean, and the error mean what they mean for
// [AdmitRoutedSteps].
func AdmitPartitionedUniqueIndex(ctx context.Context, pool *pgxpool.Pool, st statement.Statement, schema string, steps []string) (verdict.Verdict, bool, error) {
	return admitRouted(st, schema, steps, func(steps []string) error {
		if len(steps) != 1 {
			return fmt.Errorf("%w: the partitioned index build runs one statement, got %d", executor.ErrInvariantViolation, len(steps))
		}
		return executor.AdmitPartitionedUniqueIndex(ctx, pool, steps[0])
	})
}

// AdmitPartitionedForeignKeyRequest is [AdmitRoutedSteps] for a statement
// routed to the partitioned foreign key build, whose one step is the ADD
// FOREIGN KEY itself: it runs the build's own static admission, so an
// unnamed foreign key, or one with a clause the build cannot carry to every
// partition, is refused in the dry run as it is in the run. The build's
// checks of the referenced table and the shape of the tree are
// [AdmitPartitionedForeignKeyCatalog]'s.
func AdmitPartitionedForeignKeyRequest(st statement.Statement, schema string, steps []string) (verdict.Verdict, bool, error) {
	return admitRouted(st, schema, steps, func(steps []string) error {
		if len(steps) != 1 {
			return fmt.Errorf("%w: the partitioned foreign key build runs one statement, got %d", executor.ErrInvariantViolation, len(steps))
		}
		return executor.AdmitPartitionedForeignKeyShape(steps[0])
	})
}

// AdmitOnlineAttachRequest is [AdmitRoutedSteps] for a statement routed to
// the online attach, whose one step is the ATTACH PARTITION itself: it runs
// the attach's own static admission, so a shape the attach does not take is
// refused in the dry run as it is in the run. What the attach decides from
// the catalog is [AdmitOnlineAttachCatalog]'s.
func AdmitOnlineAttachRequest(st statement.Statement, schema string, steps []string) (verdict.Verdict, bool, error) {
	return admitRouted(st, schema, steps, func(steps []string) error {
		if len(steps) != 1 {
			return fmt.Errorf("%w: the online attach runs one statement, got %d", executor.ErrInvariantViolation, len(steps))
		}
		return executor.AdmitAttachPartitionShape(steps[0])
	})
}

// AdmitOnlineAttachCatalog is the catalog half of the online attach's
// admission, for a statement [AdmitOnlineAttachRequest] admitted, read from
// the live catalog on pool: a table the attach does not take, a bound it
// cannot prove, a unique index or key of the parent that does not contain
// the partition key of a partitioned table to attach or of a sub-partitioned
// partition below it, a parent index or key the attach cannot give the
// table (an EXCLUDE constraint, a DEFERRABLE key, or a key whose index is
// not the plain unique btree index on its columns), a column the parent
// declares NOT NULL that the attach cannot set NOT NULL without a scan (a
// nullable column of a composite type, or a NOT VALID not-null constraint),
// and a DEFAULT partition
// whose write window acceptWindow does not accept are refused with the
// verdicts [Run] ends in,
// decided from the same checks the attach makes before it gives the table
// anything. Unlike
// the run's refusal, it drops no proof an earlier accepted run left on the
// DEFAULT partition. A table already attached to the parent under another
// bound is the attach's failed verdict, not a refusal, so it is returned as
// an error, where [Run] returns one. The checks the attach makes while it
// gives the table what it needs, such as the parent's CHECKs it must match
// and the indexes it builds, are not part of it, so a dry run does not claim
// them.
// The verdict, the boolean, and the error mean what they mean for
// [AdmitRoutedSteps]. The window is [DefaultWriteWindowAccepted] when the
// admitted attach opens the DEFAULT partition's write window, which only an
// accepted window admits, so the plan can say the run will not refuse it.
//
// acceptWindow is taken as given: a caller sets it only after
// [AdmitAcceptDefaultWriteWindow] has checked that the acknowledgement names
// the table, as [Run] checks it before it runs anything.
func AdmitOnlineAttachCatalog(ctx context.Context, pool *pgxpool.Pool, st statement.Statement, schema string, steps []string, acceptWindow bool) (verdict.Verdict, bool, DefaultWriteWindow, error) {
	var (
		windowErr   error
		opensWindow bool
	)
	v, refused, err := admitRoutedAs(st, schema, steps, func(steps []string) error {
		if len(steps) != 1 {
			return fmt.Errorf("%w: the online attach runs one statement, got %d", executor.ErrInvariantViolation, len(steps))
		}
		var err error
		opensWindow, err = executor.AdmitAttachPartition(ctx, pool, steps[0], acceptWindow)
		if errors.Is(err, executor.ErrAttachPartitionDefaultWindow) {
			// The window's refusal carries its own verdict, built below.
			windowErr = err
			return nil
		}
		return err
	}, func(err error) (verdict.Refusal, bool) { return onlineAttachRunRefusal(err, nil) })
	if err != nil {
		return verdict.Verdict{}, false, NoDefaultWriteWindow, err
	}
	if refused {
		return v, true, NoDefaultWriteWindow, nil
	}
	if windowErr == nil {
		if opensWindow {
			return verdict.Verdict{}, false, DefaultWriteWindowAccepted, nil
		}
		return verdict.Verdict{}, false, NoDefaultWriteWindow, nil
	}
	target := st
	if st.Schema() == "" {
		if target, err = resolveForVerdict(st, schema); err != nil {
			return verdict.Verdict{}, false, NoDefaultWriteWindow, err
		}
	}
	return defaultWindowRefusalVerdict(target, windowErr), true, NoDefaultWriteWindow, nil
}

// DefaultWriteWindow is what an admitted online attach does to the parent's
// DEFAULT partition, as [AdmitOnlineAttachCatalog] reports it. It is a type
// of its own, not a second boolean beside the refusal, so a caller cannot
// read one for the other.
type DefaultWriteWindow int

const (
	// NoDefaultWriteWindow is an attach that opens no write window: the
	// parent has no DEFAULT partition, the table is already attached, or
	// the attach was refused.
	NoDefaultWriteWindow DefaultWriteWindow = iota
	// DefaultWriteWindowAccepted is an attach that opens the DEFAULT
	// partition's write window, which the acknowledgement accepted.
	DefaultWriteWindowAccepted
)

// AdmitPartitionedForeignKeyCatalog is the catalog half of the partitioned
// foreign key build's admission, for a statement
// [AdmitPartitionedForeignKeyRequest] admitted, read from the live catalog
// on pool: a referenced table the build does not take (partitioned, foreign,
// a view, the table itself, or one of its partitions), a sub-partitioned
// partition, an ON DELETE column list on PostgreSQL 14, and a statement
// with no referenced column list whose referenced table has no primary key,
// a deferrable one, or one of another number of columns are refused as
// the build refuses them under its table lock before it gives any partition
// the foreign key. A partition tree holding a
// foreign table or a partition whose detach has not finished is the build's
// failed verdict, not a refusal, so it is returned as an error, where [Run]
// returns one. The build's checks of the parent's constraints are not part
// of it, so a dry run does not claim them. The verdict, the boolean, and the
// error mean what they mean for [AdmitRoutedSteps].
func AdmitPartitionedForeignKeyCatalog(ctx context.Context, pool *pgxpool.Pool, st statement.Statement, schema string, steps []string) (verdict.Verdict, bool, error) {
	return admitRoutedAs(st, schema, steps, func(steps []string) error {
		if len(steps) != 1 {
			return fmt.Errorf("%w: the partitioned foreign key build runs one statement, got %d", executor.ErrInvariantViolation, len(steps))
		}
		return executor.AdmitPartitionedForeignKey(ctx, pool, steps[0])
	}, partitionedForeignKeyCatalogRefusal)
}

// partitionedForeignKeyCatalogRefusal classifies a refusal of the
// partitioned foreign key build's catalog admission as the build's refusal
// verdict classifies it: a shape refusal is an admission refusal, and the
// referenced table and the sub-partitioned tree are the build's own catalog
// refusals.
func partitionedForeignKeyCatalogRefusal(err error) (verdict.Refusal, bool) {
	if r, ok := admissionRefusal(err); ok {
		return r, true
	}
	return partitionedForeignKeyRefusal(err)
}

// AdmitCopySwapRoute is the dry run's reading of the gate that keeps the
// copy-and-swap route closed until a run opens it: when rs, st's routed
// statement, would run through copy-and-swap under opts — the router sends
// it there, or st resumes a copy-and-swap run stopped on schema.table — and
// opts keep the route closed, it returns the verdict [Run] ends in: reason
// copy-and-swap-refused, cause copy-and-swap-not-enabled, or
// partitioned-index-rebuild for a retype the route takes only because a
// partitioned parent's partitioned index reads the column. It asks the
// predicate Run asks, so a dry run handed the options the run would take
// cannot report as executable a statement the run refuses, and one handed
// the opened route reports the plan as before. Run asks it once the
// stopped-run and destructive gates have passed, and so should the dry
// run. read is the [StoppedRun] of the resolved target schema.table.
// schema, the verdict, and the error mean what they mean for
// [AdmitRoutedSteps]; the boolean is true when it refuses.
func AdmitCopySwapRoute(st statement.Statement, read StoppedRun, rs router.Statement, opts Options) (verdict.Verdict, bool, error) {
	schema := read.schema
	unqualified := st.Schema() == "" && st.Table() != ""
	if unqualified && schema == "" {
		return verdict.Verdict{}, false, fmt.Errorf("admit copy-and-swap route for %s: %w", st.Table(), errAdmissionSchemaUnknown)
	}
	stopped, err := read.forStatement(st)
	if err != nil {
		return verdict.Verdict{}, false, err
	}
	resumes := stopped.resumedBy(st)
	if !refusesClosedCopySwap(rs, resumes, opts) {
		return verdict.Verdict{}, false, nil
	}
	target := st
	if unqualified {
		if target, err = resolveForVerdict(st, schema); err != nil {
			return verdict.Verdict{}, false, err
		}
	}
	return closedCopySwapVerdict(target, rs, resumes, opts), true, nil
}

// AdmitCopySwapPartitioning is the dry run's reading of the copy-and-swap
// route's partition refusal, for a statement routed to the copy-and-swap
// backend: a target that is a partitioned parent, a partition, or part of
// an inheritance tree is refused with the verdict [Run] ends in when the
// route's preflight refuses it — reason copy-and-swap-refused, cause
// copy-and-swap-partitioned, or the unlogged or forced row security cause,
// of the table or a partition of it, the preflight decides first — read
// from the live catalog on pool through
// preflight.CheckCopySwapPartitioning. It claims nothing else the route's
// preflight decides: the privileges, every other table's shape, and the
// cluster and volume are read when the route runs, as is whether the run
// opened the route at all; [PreviewCopySwapEnvironment] adds to its refusal
// the advisory environment causes [Run] lists beside the same refusal. A
// host that plans through the library calls it with a pool from
// pkg/dbconn. schema and the verdict, the boolean, and the
// error mean what they mean for [AdmitRoutedSteps]: the boolean is true
// when it refuses, the opposite sense of [AdmitPlanCopySwapPreflight],
// which follows [AdmitPlan].
func AdmitCopySwapPartitioning(ctx context.Context, pool *pgxpool.Pool, st statement.Statement, schema string) (verdict.Verdict, bool, error) {
	unqualified := st.Schema() == "" && st.Table() != ""
	if unqualified && schema == "" {
		return verdict.Verdict{}, false, fmt.Errorf("admit copy-and-swap partitioning for %s: %w", st.Table(), errAdmissionSchemaUnknown)
	}
	target := st
	if unqualified {
		resolved, err := resolveForVerdict(st, schema)
		if err != nil {
			return verdict.Verdict{}, false, err
		}
		target = resolved
	}
	err := preflight.CheckCopySwapPartitioning(ctx, pool, target.Schema(), target.Table())
	if err == nil {
		return verdict.Verdict{}, false, nil
	}
	v, err := copySwapPreflightVerdict(target, err)
	if err != nil {
		return verdict.Verdict{}, false, err
	}
	return v, true, nil
}

// AdmitPartitionedKeyRequest is [AdmitRoutedSteps] for a statement routed to
// the partitioned key build, whose one step is the ADD PRIMARY KEY or ADD
// UNIQUE itself: it runs the build's own static admission, so an unnamed
// constraint, or one with a clause the build cannot carry to every partition,
// is refused in the dry run as it is in the run.
func AdmitPartitionedKeyRequest(st statement.Statement, schema string, steps []string) (verdict.Verdict, bool, error) {
	return admitRouted(st, schema, steps, func(steps []string) error {
		if len(steps) != 1 {
			return fmt.Errorf("%w: the partitioned key build runs one statement, got %d", executor.ErrInvariantViolation, len(steps))
		}
		return executor.AdmitPartitionedKeyShape(steps[0])
	})
}

// AdmitPartitionedKeyCatalog is the catalog half of the partitioned key
// build's admission, for a statement [AdmitPartitionedKeyRequest] admitted,
// read from the live catalog on pool: a key that does not include every
// partition key column of every partitioned table under the target is
// refused as the build refuses it under its table lock before it creates
// anything. The build's checks of
// the parent (a constraint in the way, a nullable primary key column) are not
// part of it, so a dry run does not claim them. The verdict, the boolean, and
// the error mean what they mean for [AdmitRoutedSteps].
func AdmitPartitionedKeyCatalog(ctx context.Context, pool *pgxpool.Pool, st statement.Statement, schema string, steps []string) (verdict.Verdict, bool, error) {
	return admitRouted(st, schema, steps, func(steps []string) error {
		if len(steps) != 1 {
			return fmt.Errorf("%w: the partitioned key build runs one statement, got %d", executor.ErrInvariantViolation, len(steps))
		}
		return executor.AdmitPartitionedKey(ctx, pool, steps[0])
	})
}

// admitRouted qualifies the steps of an unqualified st and applies admit to
// them, returning the refusal verdict [Run] ends in when admit refuses.
func admitRouted(st statement.Statement, schema string, steps []string, admit func([]string) error) (verdict.Verdict, bool, error) {
	return admitRoutedAs(st, schema, steps, admit, admissionRefusal)
}

// admitRoutedAs is admitRouted with the refusals of admit classified by
// classify instead of the imperative admission sentinels alone.
func admitRoutedAs(st statement.Statement, schema string, steps []string, admit func([]string) error,
	classify func(error) (verdict.Refusal, bool)) (verdict.Verdict, bool, error) {
	unqualified := st.Schema() == "" && st.Table() != ""
	if unqualified && schema == "" {
		return verdict.Verdict{}, false, fmt.Errorf("admit routed steps for %s: %w", st.Table(), errAdmissionSchemaUnknown)
	}
	admitted := steps
	if unqualified {
		var err error
		if admitted, err = qualifySteps(steps, schema); err != nil {
			return verdict.Verdict{}, false, err
		}
	}
	admitErr := admit(admitted)
	if admitErr == nil {
		return verdict.Verdict{}, false, nil
	}
	r, ok := classify(admitErr)
	if !ok {
		return verdict.Verdict{}, false, fmt.Errorf("admit routed steps for %s: %w", qualified(st), admitErr)
	}
	target := st
	if unqualified {
		resolved, err := resolveForVerdict(st, schema)
		if err != nil {
			return verdict.Verdict{}, false, err
		}
		target = resolved
	}
	return admissionRefusalVerdict(target, admitErr, r, false), true, nil
}

// qualifySteps returns steps with their table in schema.
func qualifySteps(steps []string, schema string) ([]string, error) {
	qualifiedSteps := make([]string, len(steps))
	for i, sql := range steps {
		q, err := statement.Qualify(sql, schema)
		if err != nil {
			return nil, fmt.Errorf("qualify step %d of %d for admission: %w", i+1, len(steps), err)
		}
		qualifiedSteps[i] = q
	}
	return qualifiedSteps, nil
}

// resolveForVerdict qualifies an unqualified st with schema the way [Run]'s
// target resolution does before admission. Like that resolution it refuses
// commented input, which the re-emitted statement would silently drop, so
// the dry run ends in the error [Run] returns rather than a refusal it never
// reaches.
func resolveForVerdict(st statement.Statement, schema string) (statement.Statement, error) {
	if err := statement.CheckNoComments(st.SQL()); err != nil {
		return statement.Statement{}, err
	}
	return qualifyStatement(st, schema)
}
