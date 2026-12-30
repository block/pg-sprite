package migrate

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/statement"
	"github.com/block/pg-sprite/pkg/verdict"
)

// ErrConnectionRequired is returned by [Run] and [RunDesired] when a
// statement is a CREATE INDEX on a partitioned table, or by [Run] when it is
// an ADD PRIMARY KEY or ADD UNIQUE on one, or an ADD FOREIGN KEY on one before
// PostgreSQL 18, and Options.Connection is unset, and by [RunRowSecurity],
// [RunReviewedRowSecurity], and [RunReviewedCreateWithRowSecurity] whenever
// it is unset. The partitioned index, key, and foreign key builds take the
// parent's table lock on a dedicated session of their own, and a row
// security change takes its table's lock the same way, so they need the
// connection the pool was dialed with, not the pool alone; a library caller
// that builds Options by hand wires it, the CLI always does. It is a
// sentinel so an embedder can tell the missing wiring apart from an
// operational failure with [errors.Is]. Nothing has been executed when it is
// returned: [RunDesired] checks it for the whole plan
// before its first statement, [Run] before the statement's first step, and
// the row security doors before they open anything.
var ErrConnectionRequired = errors.New(
	"Options.Connection must name the database the pool was dialed with; the partitioned index, key, and foreign key builds and a row security change open their table lock session from it")

// PartitionedIndexConnectionMismatchError is returned by [Run] and
// [RunDesired], and by the row security doors ([RunRowSecurity],
// [RunReviewedRowSecurity], and [RunReviewedCreateWithRowSecurity]), when
// Options.Connection reaches a database other than the one the pool was
// dialed with. The build takes its table lock on a session opened
// from the connection and runs every other statement on the pool. An advisory
// lock excludes only sessions of the database it was taken in, so a lock taken
// in another database would not keep a second run off the table. Nothing has
// been executed when it is returned; it is a wiring mistake that no retry
// corrects, so match it with [errors.AsType] and fix the wiring rather than
// routing it as an outcome. A database is told from another by the cluster's
// system identifier together with the database name, which is unique only
// within a cluster. Both identifiers are stable fingerprints of a server, so a
// caller that posts results to a shared surface logs the fields and shows a
// fixed line rather than the raw text.
type PartitionedIndexConnectionMismatchError struct {
	// PoolCluster and PoolDatabase identify the database the pool reaches.
	PoolCluster  string
	PoolDatabase string
	// ConnectionCluster and ConnectionDatabase identify the database
	// Options.Connection reaches.
	ConnectionCluster  string
	ConnectionDatabase string
}

// Error implements the error interface.
func (e *PartitionedIndexConnectionMismatchError) Error() string {
	if e.PoolCluster != e.ConnectionCluster {
		return fmt.Sprintf("Options.Connection reaches database %q on cluster %s, the pool database %q on cluster %s; both must name the database the pool was dialed with",
			e.ConnectionDatabase, e.ConnectionCluster, e.PoolDatabase, e.PoolCluster)
	}
	return fmt.Sprintf("Options.Connection reaches database %q, the pool database %q on the same cluster; both must name the database the pool was dialed with",
		e.ConnectionDatabase, e.PoolDatabase)
}

// partitionedIndexDatabase is what tells one session's database from another's:
// the cluster's system identifier and the database name within it.
type partitionedIndexDatabase struct {
	cluster  string
	database string
}

const partitionedIndexDatabaseSQL = `
	SELECT s.system_identifier::pg_catalog.text, pg_catalog.current_database()
	FROM pg_catalog.pg_control_system() s`

func readPartitionedIndexDatabase(ctx context.Context, session dbconn.RowQuerier) (partitionedIndexDatabase, error) {
	var id partitionedIndexDatabase
	err := session.QueryRow(ctx, partitionedIndexDatabaseSQL).Scan(&id.cluster, &id.database)
	return id, err
}

// checkPartitionedIndexConnection proves the partitioned index build's wiring
// before it opens anything: Options.Connection is set ([ErrConnectionRequired])
// and a session dialed from it is in the pool's database
// ([PartitionedIndexConnectionMismatchError]). A session that could not be
// opened or identified is an ordinary error, since nothing is known about where
// it would have landed. RunDesired asks it during whole-plan admission, and the
// build asks it again when it runs.
// INV: LK-1 — the lock session is proven to be in the pool's database before
// it is opened, so the lock it takes excludes the runs that work this table.
func checkPartitionedIndexConnection(ctx context.Context, pool *pgxpool.Pool, opts Options) (err error) {
	if opts.Connection.URL == "" {
		return ErrConnectionRequired
	}
	poolID, err := readPartitionedIndexDatabase(ctx, pool)
	if err != nil {
		return fmt.Errorf("identify the pool's database: %w", err)
	}
	conn, err := dbconn.ConnectSession(ctx, opts.Connection)
	if err != nil {
		return fmt.Errorf("open a session from Options.Connection: %w", err)
	}
	defer func() {
		if closeErr := conn.Close(context.WithoutCancel(ctx)); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close the session opened from Options.Connection: %w", closeErr))
		}
	}()
	connID, err := readPartitionedIndexDatabase(ctx, conn)
	if err != nil {
		return fmt.Errorf("identify the database Options.Connection reaches: %w", err)
	}
	if connID != poolID {
		return &PartitionedIndexConnectionMismatchError{
			PoolCluster: poolID.cluster, PoolDatabase: poolID.database,
			ConnectionCluster: connID.cluster, ConnectionDatabase: connID.database,
		}
	}
	return nil
}

// partitionedIndexBuild runs a CREATE INDEX on a partitioned table as the
// partition-aware index build and ends in one verdict. The statement is the
// request itself, not the planner's steps: the substitute the planner made
// for a plain table, a concurrent build, cannot run on a partitioned parent.
// The partitions are listed when the build runs. A failure leaves the parent's
// invalid index and the partition indexes built so far; running the same
// statement again resumes from them, and the failed verdict says so. A unique
// build stopped by a partition's rows removes them instead, and its verdict's
// partitioned_index_fault says whether anything remains.
func partitionedIndexBuild(ctx context.Context, pool *pgxpool.Pool, pt preflight.PreflightedTable,
	st statement.Statement, opts Options, step int, logger *slog.Logger) (verdict.Verdict, error) {
	if err := checkPartitionedIndexConnection(ctx, pool, opts); err != nil {
		return verdict.Verdict{}, fmt.Errorf("migrate: %w", err)
	}
	logger.Debug("routing a CREATE INDEX on a partitioned table to the partitioned index build",
		"table", qualified(st))
	start := time.Now()
	rep, err := executor.BuildPartitionedIndexAsStep(ctx, opts.Connection, pool, pt, st.SQL(),
		opts.Budget.Concurrent, opts.runStep(step))
	elapsed := time.Since(start)
	if err != nil {
		if v, refused := execRefusal(st, err, true, false, true); refused {
			logger.Debug("partitioned index build refused",
				"reason", string(v.Reason), "elapsed", elapsed)
			return v, nil
		}
		v := partitionedIndexFailureVerdict(st, err)
		logger.Debug("partitioned index build failed", "code", v.Code, "elapsed", elapsed)
		return v, fmt.Errorf("run schema change on %s: %w", qualified(st), err)
	}
	logger.Debug("partitioned index build committed",
		"table", qualified(st), "index", rep.Index, "partitions", rep.Partitions, "worked", len(rep.Worked), "elapsed", elapsed)
	return verdict.Verdict{
		Outcome:   verdict.OutcomeExecuted,
		Statement: st.SQL(),
		Table:     qualified(st),
		Detail:    partitionedIndexDetail(rep),
	}, nil
}

// partitionedIndexDetail says what a finished build did, in one sentence.
func partitionedIndexDetail(rep executor.PartitionedIndexReport) string {
	return fmt.Sprintf("the table is partitioned, so pg-sprite built index %s partition by partition and attached each one: "+
		"%d partitions, %d given an index by this run; the index is valid",
		rep.Index, rep.Partitions, len(rep.Worked))
}

// partitionedIndexFailureVerdict is the failed verdict for a partitioned
// index build that stopped. The build never rolls back what it finished, and
// the error alone does not say how much that was: a refusal can come from the
// first catalog read or from a later one after indexes had committed. The
// detail therefore claims neither that nothing changed nor what remains; it
// says earlier steps may have committed and how to find out, and that running
// the same statement again resumes from whatever the build had finished.
// A lock session that cannot read when it started stops the build before
// its lock is taken, so that detail says the build created nothing.
func partitionedIndexFailureVerdict(st statement.Statement, err error) verdict.Verdict {
	v := verdict.Verdict{
		Outcome:   verdict.OutcomeFailed,
		Code:      string(executor.OutcomeCode(err)),
		Statement: st.SQL(),
		Table:     qualified(st),
	}
	if lost, ok := errors.AsType[*executor.PartitionedIndexLockLostError](err); ok {
		v.Detail = partitionedIndexLockLostDetail(v.Table, lost)
		v.PartitionedIndexLockLost = partitionedIndexLockLostField(lost)
		return v
	}
	if _, commitUnknown := errors.AsType[*executor.CommitOutcomeUnknownError](err); commitUnknown {
		v.Detail = fmt.Sprintf("outcome unknown: a COMMIT did not return success, so whether the last step of the partitioned index build committed "+
			"cannot be established from the client; inspect the indexes of %s and its partitions, then run the same statement again to resume", v.Table)
		return v
	}
	if errors.Is(err, dbconn.ErrSessionStartHidden) {
		v.Detail = sessionStartHiddenDetail("partitioned index build")
		return v
	}
	if fault, dataFault := partitionedIndexDataFault(err); dataFault {
		v.PartitionedIndexFault = fault
		v.Detail = partitionedIndexDataFaultDetail(v.Table, fault)
		return v
	}
	if cancelled, ok := partitionedIndexCancel(err); ok {
		v.PartitionedIndexCancel = partitionedIndexCancelField(cancelled)
		v.Detail = partitionedIndexCancelDetail(v.Table, cancelled)
		return v
	}
	if executor.Code(v.Code).Permanent() {
		// A permanent cause fails a rerun the same way until it is fixed.
		v.Detail = fmt.Sprintf("the partitioned index build stopped on a cause that a rerun does not clear (%s); steps before the stop may have committed, "+
			"so inspect the indexes of %s and its partitions, fix the cause the error names, then run the same statement again to resume from whatever it had built", v.Code, v.Table)
		return v
	}
	v.Detail = fmt.Sprintf("the partitioned index build stopped before it finished; steps before the stop may have committed, "+
		"so inspect the indexes of %s and its partitions, then run the same statement again to resume from whatever it had built", v.Table)
	return v
}

// partitionedIndexDataFault reads, from a partitioned index build that
// stopped on one partition's rows, the partition and the invalid index the
// failed build left there, for the failed verdict's typed field. Its code is
// data-fault. When the run proved that index its own, a rerun once the rows
// are corrected proves it abandoned, drops it, and builds it again, so the
// fault is resumable and names the partition. An invalid index the run
// could not prove its own is placed on no table and is not resumable: it
// gets the investigation steps the plain build gives. A unique build that
// removed what it had made (*executor.PartitionedIndexUnwindError) is unwound
// when nothing remains, and names what remains otherwise. The partitioned key
// build reads its duplicate rows the same way; it never unwinds, so its fault
// is never unwound and names nothing remaining. It reports false for every
// other failure.
func partitionedIndexDataFault(err error) (*verdict.PartitionedIndexFault, bool) {
	invalidErr, ok := errors.AsType[*executor.InvalidIndexError](err)
	if !ok || invalidErr.Code() != executor.CodeDataFault {
		return nil, false
	}
	fault := &verdict.PartitionedIndexFault{Index: pgx.Identifier{invalidErr.Schema, invalidErr.Index}.Sanitize()}
	if errors.Is(invalidErr.Cleanup, executor.ErrBuildLeftInvalidIndex) {
		fault.Partition = pgx.Identifier{invalidErr.Schema, invalidErr.Table}.Sanitize()
		fault.Resumable = true
	}
	if unwound, ok := errors.AsType[*executor.PartitionedIndexUnwindError](err); ok {
		fault.Remaining = unwound.Remaining
		fault.Unwound = len(unwound.Remaining) == 0
	}
	return fault, true
}

// partitionedIndexDataFaultDetail says what a partitioned index build that
// stopped on one partition's rows left, for the failed verdict's detail: a
// rerun meets the same rows until they are corrected, so the detail names
// the partition and its index, and says what remains. A unique build removes
// what it made, and the detail says it left nothing or names what it could
// not remove. A build that is not unique leaves the parent's invalid index
// with the partition indexes built so far, and the failed build's own
// invalid index on that partition. Partitions are processed one at a time
// and the build stops at the first fault, so the partitions after this one
// are not reached and a rerun can stop on one of them in turn.
func partitionedIndexDataFaultDetail(table string, fault *verdict.PartitionedIndexFault) string {
	if fault.Unwound {
		return fmt.Sprintf("%s; the partitioned unique index build stopped there and removed every index it had made — the index of %s, "+
			"the partition indexes attached to it, and the failed build's invalid index %s — so no partition created later inherits it: "+
			"correct the rows, then run the same statement again; it builds the index from the beginning, and a partition whose rows break the index stops the build and removes what it made the same way",
			rowsViolateIndex(partitionRows(fault), fault.Index), table, fault.Index)
	}
	if len(fault.Remaining) > 0 {
		next := "correct the rows, then run the same statement again; it resumes from what remains, and a partition whose rows still break the index stops it and removes what it made"
		if !fault.Resumable {
			next = unprovenInvalidIndexLeftover
		}
		return fmt.Sprintf("%s; the partitioned unique index build stopped there and could not remove every index it had made, and the returned error says why: %s remain, "+
			"and a partition created later under %s gets a valid copy of each partitioned index among them, which refuses duplicate keys; %s",
			rowsViolateIndex(partitionRows(fault), fault.Index), strings.Join(fault.Remaining, ", "), table, next)
	}
	if !fault.Resumable {
		return fmt.Sprintf("%s; the partitioned index build stopped there, %s; %s",
			rowsViolateIndex("the rows of a partition", fault.Index), partitionedBuildStoppedLeaves(table), unprovenInvalidIndexLeftover)
	}
	return fmt.Sprintf("%s; the partitioned index build stopped there, %s, and %s invalid on %s — correct the rows, then run the same statement again: "+
		"it drops that invalid index, builds it again, and resumes from what it had built, and a later partition whose rows break the index stops it the same way",
		rowsViolateIndex("the rows of partition "+fault.Partition, fault.Index), partitionedBuildStoppedLeaves(table), fault.Index, fault.Partition)
}

// partitionedIndexCancel returns the *executor.PartitionedIndexCancelError
// of a partitioned index build stopped by its caller or from outside. It
// reports false for every other failure, and for a stop whose code an
// unknown commit or an invariant violation decides, which keep their own
// details.
func partitionedIndexCancel(err error) (*executor.PartitionedIndexCancelError, bool) {
	cancelled, ok := errors.AsType[*executor.PartitionedIndexCancelError](err)
	if !ok {
		return nil, false
	}
	switch cancelled.Code() {
	case executor.CodeCancelledByCaller, executor.CodeCancelledExternally:
		return cancelled, true
	default:
		return nil, false
	}
}

// partitionedIndexCancelField is the verdict's typed account of what the
// stopped build did with its ON ONLY indexes, nil when it has none to
// report.
func partitionedIndexCancelField(cancelled *executor.PartitionedIndexCancelError) *verdict.PartitionedIndexCancel {
	if len(cancelled.Removed)+len(cancelled.Kept)+len(cancelled.Remaining) == 0 {
		return nil
	}
	return &verdict.PartitionedIndexCancel{Removed: cancelled.Removed, Kept: cancelled.Kept, Remaining: cancelled.Remaining}
}

// partitionedIndexCancelDetail says what a stopped partitioned index build
// removed and left, for the failed verdict's detail. A stop is resumable:
// the partition indexes stay, and running the same statement again recovers
// a failed partition build's leftover and resumes. A unique build removes
// its ON ONLY indexes that nothing is attached to; the detail names them,
// each kept with what dropping it costs, and each that remains with the
// DROP INDEX that removes it.
func partitionedIndexCancelDetail(table string, cancelled *executor.PartitionedIndexCancelError) string {
	parts := []string{"the caller stopped the partitioned index build before it finished"}
	if cancelled.Cause == nil {
		parts = []string{"a partition's build was cancelled from outside pg-sprite, which stopped the partitioned index build before it finished"}
	}
	parts = append(parts, partitionedIndexCancelParts(table, cancelled)...)
	parts = append(parts, fmt.Sprintf("the partition indexes of %s built before the stop stay; run the same statement again to resume from them", table))
	return strings.Join(parts, "; ")
}

// partitionedIndexCancelParts are the clauses of a stop's detail that name
// what the cleanup removed, kept, and left of the build's ON ONLY indexes on
// table, each kept or left one with the DROP INDEX that removes it.
func partitionedIndexCancelParts(table string, cancelled *executor.PartitionedIndexCancelError) []string {
	var parts []string
	if len(cancelled.Removed) > 0 {
		parts = append(parts, fmt.Sprintf("it removed %s, which no partition index was attached to, so no partition created later inherits it",
			strings.Join(cancelled.Removed, ", ")))
	}
	for _, name := range cancelled.Kept {
		parts = append(parts, fmt.Sprintf("it kept index %s, because partition indexes are attached under it, and a partition created later under %s gets it as a valid copy "+
			"until the rerun finishes it; DROP INDEX %s would also drop the partition indexes attached under it, discarding the work built before the stop",
			name, table, name))
	}
	for _, name := range cancelled.Remaining {
		parts = append(parts, fmt.Sprintf("it left index %s, which a partition created later under %s gets as a valid copy, and the returned error says why; "+
			"the rerun finishes it, or to back out, run DROP INDEX %s", name, table, name))
	}
	return parts
}

// partitionedIndexLockLostField is the verdict's typed account of the
// indexes a build whose lock was lost left, each index and its table
// schema-qualified and quoted; nil when the build read the catalog back
// and it held nothing.
func partitionedIndexLockLostField(lost *executor.PartitionedIndexLockLostError) *verdict.PartitionedIndexLockLost {
	if len(lost.Leftovers) == 0 && lost.ReadBack == nil {
		return nil
	}
	field := &verdict.PartitionedIndexLockLost{Unverified: lost.ReadBack != nil}
	for _, l := range lost.Leftovers {
		field.Remaining = append(field.Remaining, verdict.PartitionedIndexLeftover{
			Index:       pgx.Identifier{l.Schema, l.Index}.Sanitize(),
			Table:       pgx.Identifier{l.Schema, l.Table}.Sanitize(),
			Partitioned: l.Partitioned,
			Drop:        l.Drop,
		})
	}
	return field
}

// partitionedIndexLockLostDetail says what a partitioned index build whose
// table lock was lost left, for the failed verdict's detail. Without the
// lock the build drops nothing, so each index it left is named
// with the statement that removes it; the code is invariant-violation, and
// an operator inspects the catalog before rerunning or backing out.
func partitionedIndexLockLostDetail(table string, lost *executor.PartitionedIndexLockLostError) string {
	parts := []string{fmt.Sprintf("the table lock of %s was lost while the partitioned index build ran, so the build stopped and dropped nothing", table)}
	parts = append(parts, partitionedIndexLockLostParts(lost)...)
	parts = append(parts, partitionedIndexLockLostNextStep(table, lost))
	return strings.Join(parts, "; ")
}

// partitionedIndexLockLostNextStep is the closing clause of a lost lock's
// detail: find what took the lock session, then resume, or remove the
// indexes the detail names when it names any.
func partitionedIndexLockLostNextStep(table string, lost *executor.PartitionedIndexLockLostError) string {
	step := fmt.Sprintf("inspect the indexes of %s and its partitions and find what took the lock session, then run the same statement again to resume", table)
	if len(lost.Leftovers) == 0 {
		return step
	}
	return step + ", or remove the indexes named"
}

// partitionedIndexLockLostParts are the clauses of a lost lock's detail that
// name each index the build left with the statement that removes it, and
// say when the build could not read them back.
func partitionedIndexLockLostParts(lost *executor.PartitionedIndexLockLostError) []string {
	var parts []string
	for _, l := range lost.Leftovers {
		parts = append(parts, fmt.Sprintf("it left index %s on %s; to back out, run %s",
			pgx.Identifier{l.Schema, l.Index}.Sanitize(), pgx.Identifier{l.Schema, l.Table}.Sanitize(), l.Drop))
	}
	if lost.ReadBack != nil {
		parts = append(parts, "the build could not read back what it left, so some of these may already be gone")
	}
	return parts
}

// partitionRows names the rows that broke the index: the partition's, when
// the run placed its index on it.
func partitionRows(fault *verdict.PartitionedIndexFault) string {
	if fault.Partition == "" {
		return "the rows of a partition"
	}
	return "the rows of partition " + fault.Partition
}

// partitionedBuildStoppedLeaves says what a partitioned index build that
// stopped on one partition leaves on the rest of the tree. A sub-partition's
// own index is attached to its parent's only once all its partitions have
// theirs, so the partition indexes built so far are not all attached to the
// table's index; the clause therefore says only that they remain.
func partitionedBuildStoppedLeaves(table string) string {
	return fmt.Sprintf("leaving the index of %s invalid, the partition indexes built before the stop in place, and the partitions after it not yet reached by this run", table)
}
