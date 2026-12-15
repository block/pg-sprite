package executor

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/dbconn"
)

// staleProofFixture is the state every proof-staleness test starts from: a
// table with duplicate rows, the invalid leftover of a failed unique build
// on it, the observation the recovery would act on, and the resolved
// target — taken before the test moves the catalog under them.
//
// pool is the engine's bounded session (every statement under its
// lock_timeout); operator stands in for an operator moving the catalog
// beside the engine. A concurrent reindex waits for every older snapshot
// in its database, so under the engine's lock_timeout an unrelated
// session's open transaction would cancel it. The fixture therefore runs
// in a database of its own, where only its sessions hold snapshots, and
// the operator session follows the policy the engine sets for its own
// concurrent builds (LK-2): no lock_timeout, one overall statement
// deadline, so a wait is bounded without being cut short.
type staleProofFixture struct {
	pool     *pgxpool.Pool
	operator *pgxpool.Pool
	conn     *pgxpool.Conn
	schema   string
	target   indexTarget
	existing invalidIndex
}

// operatorStatementDeadline bounds every statement the fixture's operator
// session runs; it stands in for the overall deadline a concurrent build
// takes in place of a lock_timeout.
const operatorStatementDeadline = 2 * time.Minute

func newStaleProofFixture(t *testing.T) staleProofFixture {
	t.Helper()
	url := testutil.NewDatabase(t, testutil.StartPostgres(t))
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	operatorConfig, err := pgxpool.ParseConfig(url)
	require.NoError(t, err)
	// INV: LK-2 — no lock_timeout on a session that runs concurrent builds.
	operatorConfig.ConnConfig.RuntimeParams["statement_timeout"] =
		strconv.FormatInt(operatorStatementDeadline.Milliseconds(), 10)
	operator, err := pgxpool.NewWithConfig(t.Context(), operatorConfig)
	require.NoError(t, err)
	t.Cleanup(operator.Close)
	schema := testutil.NewSchema(t, operator)
	_, err = operator.Exec(t.Context(), fmt.Sprintf(
		"CREATE TABLE %[1]s.t (id int PRIMARY KEY, c int); INSERT INTO %[1]s.t VALUES (1, 7), (2, 7)", schema))
	require.NoError(t, err)
	_, err = operator.Exec(t.Context(), fmt.Sprintf("CREATE UNIQUE INDEX CONCURRENTLY idx_left ON %s.t (c)", schema))
	require.Error(t, err, "a unique build over duplicates must fail")

	conn, err := pool.Acquire(t.Context())
	require.NoError(t, err)
	t.Cleanup(conn.Release)
	build := concurrentIndexBuild{index: "idx_left", tableSchema: schema, table: "t"}
	target, err := resolveTarget(t.Context(), conn, build)
	require.NoError(t, err)
	existing, found, err := inspectInvalidIndex(t.Context(), conn, schema, "idx_left")
	require.NoError(t, err)
	require.True(t, found, "the failed build must leave an invalid entry to observe")
	return staleProofFixture{pool: pool, operator: operator, conn: conn, schema: schema, target: target, existing: existing}
}

// exec runs one statement that moves the catalog after the observation, as
// the operator.
func (f staleProofFixture) exec(t *testing.T, format string, args ...any) {
	t.Helper()
	_, err := f.operator.Exec(t.Context(), fmt.Sprintf(format, args...))
	require.NoError(t, err)
}

// makeValid turns the fixture's invalid leftover into a valid index under
// whatever name it carries, keeping its identity: with the duplicate gone,
// an in-place reindex of the entry succeeds and flips indisvalid on the
// same OID (a concurrent reindex would build a new entry instead).
func (f staleProofFixture) makeValid(t *testing.T, name string) {
	t.Helper()
	f.exec(t, "DELETE FROM %s.t WHERE id = 2", f.schema)
	f.exec(t, "REINDEX INDEX %s.%s", f.schema, name)
	var valid bool
	require.NoError(t, f.pool.QueryRow(t.Context(),
		`SELECT i.indisvalid FROM pg_index i WHERE i.indexrelid = $1`, f.existing.oid).Scan(&valid))
	require.True(t, valid, "the reindexed entry must be valid under its own OID")
}

// indexName reports the current name of the fixture's leftover by OID, or
// "" when the entry is gone.
func (f staleProofFixture) indexName(t *testing.T) string {
	t.Helper()
	var name *string
	require.NoError(t, f.pool.QueryRow(t.Context(),
		`SELECT (SELECT relname FROM pg_class WHERE oid = $1)`, f.existing.oid).Scan(&name))
	if name == nil {
		return ""
	}
	return *name
}

// TestQuarantineAbandonedIndexFailsClosedOnStaleObservation pins the
// under-lock re-verification: every way the catalog can move between the
// inspection and the lock grant must stop the rename, and the entry must
// stay exactly as the mover left it.
func TestQuarantineAbandonedIndexFailsClosedOnStaleObservation(t *testing.T) {
	t.Run("table renamed", func(t *testing.T) {
		f := newStaleProofFixture(t)
		f.exec(t, "ALTER TABLE %s.t RENAME TO t2", f.schema)

		err := quarantineAbandonedIndex(t.Context(), f.conn, f.target, "idx_left", f.existing)

		require.ErrorIs(t, err, ErrTargetIdentityChanged)
		var invalidErr *InvalidIndexError
		require.ErrorAs(t, err, &invalidErr)
		assert.Equal(t, "idx_left", invalidErr.Index)
		assert.Equal(t, "idx_left", f.indexName(t), "the entry keeps its name")
	})

	t.Run("table renamed before the inspection", func(t *testing.T) {
		// The rename lands between the resolution and the inspection: the
		// entry's table OID still matches, and the inspection reports the
		// table under its new name. The proof must not follow the rename
		// onto a table the statement never names.
		f := newStaleProofFixture(t)
		f.exec(t, "ALTER TABLE %s.t RENAME TO t2", f.schema)
		existing, found, err := inspectInvalidIndex(t.Context(), f.conn, f.schema, "idx_left")
		require.NoError(t, err)
		require.True(t, found)
		require.Equal(t, "t2", existing.table, "the inspection sees the renamed table")

		err = quarantineAbandonedIndex(t.Context(), f.conn, f.target, "idx_left", existing)

		require.ErrorIs(t, err, ErrTargetIdentityChanged)
		var invalidErr *InvalidIndexError
		require.ErrorAs(t, err, &invalidErr)
		assert.Equal(t, "t", invalidErr.Table, "the refusal names the table the statement gave")
		assert.Equal(t, "idx_left", f.indexName(t), "the entry keeps its name")
	})

	t.Run("table moved to another schema", func(t *testing.T) {
		f := newStaleProofFixture(t)
		other := testutil.NewSchema(t, f.pool)
		f.exec(t, "ALTER TABLE %s.t SET SCHEMA %s", f.schema, other)

		err := quarantineAbandonedIndex(t.Context(), f.conn, f.target, "idx_left", f.existing)

		require.ErrorIs(t, err, ErrTargetIdentityChanged)
		assert.Equal(t, "idx_left", f.indexName(t))
	})

	t.Run("table moved to another schema behind a same-named decoy", func(t *testing.T) {
		// The lock resolves the name to the decoy, and the resolved OID
		// still answers to the name "t" — in the other schema. Only the
		// schema half of the identity check tells the two apart, and it
		// must produce the identity verdict rather than let the rename
		// fail on a name the index no longer has.
		f := newStaleProofFixture(t)
		other := testutil.NewSchema(t, f.pool)
		f.exec(t, "ALTER TABLE %[1]s.t SET SCHEMA %[2]s; CREATE TABLE %[1]s.t (id int PRIMARY KEY, c int)", f.schema, other)

		err := quarantineAbandonedIndex(t.Context(), f.conn, f.target, "idx_left", f.existing)

		require.ErrorIs(t, err, ErrTargetIdentityChanged)
		assert.Equal(t, "idx_left", f.indexName(t), "the moved table's entry keeps its name")
	})

	t.Run("index renamed", func(t *testing.T) {
		f := newStaleProofFixture(t)
		f.exec(t, "ALTER INDEX %s.idx_left RENAME TO idx_moved", f.schema)

		err := quarantineAbandonedIndex(t.Context(), f.conn, f.target, "idx_left", f.existing)

		require.ErrorIs(t, err, ErrAbandonmentUnproven)
		assert.Equal(t, "idx_moved", f.indexName(t), "the entry keeps the mover's name")
	})

	t.Run("refusal after the under-lock read reports what that read saw", func(t *testing.T) {
		// The caller's observation carries no readiness; the under-lock
		// read does. A refusal that comes after that read must report the
		// readiness it read, not the caller's. The fixture's build failed
		// on rows already in the table, in its first scan, so the entry
		// was never made ready.
		f := newStaleProofFixture(t)
		f.exec(t, "ALTER INDEX %s.idx_left RENAME TO idx_moved", f.schema)
		existing := f.existing
		existing.ready = ReadinessUnknown

		err := quarantineAbandonedIndex(t.Context(), f.conn, f.target, "idx_left", existing)

		require.ErrorIs(t, err, ErrAbandonmentUnproven)
		var invalidErr *InvalidIndexError
		require.ErrorAs(t, err, &invalidErr)
		assert.Equal(t, ReadinessNotReady, invalidErr.Ready)
	})

	t.Run("refusal before the under-lock read reports the caller's readiness", func(t *testing.T) {
		f := newStaleProofFixture(t)
		f.exec(t, "ALTER TABLE %s.t RENAME TO t2", f.schema)
		existing := f.existing
		existing.ready = ReadinessUnknown

		err := quarantineAbandonedIndex(t.Context(), f.conn, f.target, "idx_left", existing)

		require.ErrorIs(t, err, ErrTargetIdentityChanged)
		var invalidErr *InvalidIndexError
		require.ErrorAs(t, err, &invalidErr)
		assert.Equal(t, ReadinessUnknown, invalidErr.Ready, "no statement under the lock read the entry")
	})

	t.Run("index made valid", func(t *testing.T) {
		f := newStaleProofFixture(t)
		f.makeValid(t, "idx_left")

		err := quarantineAbandonedIndex(t.Context(), f.conn, f.target, "idx_left", f.existing)

		require.ErrorIs(t, err, ErrAbandonmentUnproven)
		assert.Equal(t, "idx_left", f.indexName(t), "a valid index is never renamed")
	})

	t.Run("index replaced by a concurrent reindex", func(t *testing.T) {
		f := newStaleProofFixture(t)
		// A concurrent reindex builds a new entry and drops the observed
		// one: the name now carries a valid index of another identity.
		f.exec(t, "DELETE FROM %s.t WHERE id = 2", f.schema)
		f.exec(t, "REINDEX INDEX CONCURRENTLY %s.idx_left", f.schema)
		require.Empty(t, f.indexName(t), "the observed identity is gone")

		err := quarantineAbandonedIndex(t.Context(), f.conn, f.target, "idx_left", f.existing)

		require.NoError(t, err, "a gone entry leaves nothing to quarantine; the build decides on the name")
		var valid bool
		require.NoError(t, f.pool.QueryRow(t.Context(),
			`SELECT i.indisvalid FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid
			   JOIN pg_namespace n ON n.oid = c.relnamespace WHERE n.nspname = $1 AND c.relname = 'idx_left'`,
			f.schema).Scan(&valid))
		assert.True(t, valid, "the replacement is untouched")
	})

	t.Run("index dropped", func(t *testing.T) {
		f := newStaleProofFixture(t)
		f.exec(t, "DROP INDEX %s.idx_left", f.schema)

		err := quarantineAbandonedIndex(t.Context(), f.conn, f.target, "idx_left", f.existing)

		require.NoError(t, err, "a gone entry leaves nothing to quarantine")
		assert.Empty(t, f.indexName(t))
	})
}

// TestDropQuarantinedIndexFailsClosedOnStaleEntry pins the pre-drop
// re-verification: an entry that stopped being an abandonment candidate
// between the sweep's listing and its drop must survive, and the failure
// must name the entry under its quarantine name.
func TestDropQuarantinedIndexFailsClosedOnStaleEntry(t *testing.T) {
	budget := ConcurrentBudget{Overall: time.Minute}
	quarantine := func(t *testing.T, f staleProofFixture) string {
		t.Helper()
		name := quarantineName(f.existing.oid)
		f.exec(t, "ALTER INDEX %s.idx_left RENAME TO %s", f.schema, name)
		return name
	}

	t.Run("entry made valid under its quarantine name", func(t *testing.T) {
		f := newStaleProofFixture(t)
		name := quarantine(t, f)
		f.makeValid(t, name)

		_, err := dropQuarantinedIndex(t.Context(), f.pool, f.pool, f.target, f.existing, budget)

		require.ErrorIs(t, err, ErrAbandonmentUnproven)
		var invalidErr *InvalidIndexError
		require.ErrorAs(t, err, &invalidErr)
		assert.Equal(t, name, invalidErr.Index, "the failure names the entry as it is, by its quarantine name")
		assert.Equal(t, "t", invalidErr.Table)
		assert.Equal(t, name, f.indexName(t), "a valid index is never dropped")
	})

	t.Run("entry renamed away", func(t *testing.T) {
		f := newStaleProofFixture(t)
		quarantine(t, f)
		f.exec(t, "ALTER INDEX %s.%s RENAME TO idx_reclaimed", f.schema, quarantineName(f.existing.oid))

		_, err := dropQuarantinedIndex(t.Context(), f.pool, f.pool, f.target, f.existing, budget)

		require.ErrorIs(t, err, ErrAbandonmentUnproven)
		assert.Equal(t, "idx_reclaimed", f.indexName(t), "the entry keeps the mover's name")
	})

	t.Run("entry still a candidate is dropped", func(t *testing.T) {
		f := newStaleProofFixture(t)
		name := quarantine(t, f)

		dropped, err := dropQuarantinedIndex(t.Context(), f.pool, f.pool, f.target, f.existing, budget)

		require.NoError(t, err)
		assert.Equal(t, DroppedIndex{Schema: f.schema, Index: name, IndexOID: f.existing.oid, Duration: dropped.Duration}, dropped)
		assert.Positive(t, dropped.Duration)
		assert.Empty(t, f.indexName(t), "the entry is gone")
	})
}

// TestIndexFactsIsAbandonmentCandidate pins every term of the predicate
// both proofs re-check under their lock: a change in any one fact makes the
// entry something the recovery must not act on.
func TestIndexFactsIsAbandonmentCandidate(t *testing.T) {
	target := indexTarget{tableOID: 100, schema: "s"}
	candidate := indexFacts{oid: 7, name: "i", valid: false, tableOID: 100, droppable: true}
	assert.True(t, candidate.isAbandonmentCandidate(7, "i", target))

	tests := []struct {
		name  string
		facts indexFacts
	}{
		{name: "another identity under the name", facts: indexFacts{oid: 8, name: "i", tableOID: 100, droppable: true}},
		{name: "the identity under another name", facts: indexFacts{oid: 7, name: "j", tableOID: 100, droppable: true}},
		{name: "a valid index", facts: indexFacts{oid: 7, name: "i", valid: true, tableOID: 100, droppable: true}},
		{name: "an index on another table", facts: indexFacts{oid: 7, name: "i", tableOID: 200, droppable: true}},
		{name: "an index the server will not drop concurrently", facts: indexFacts{oid: 7, name: "i", tableOID: 100, droppable: false}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.False(t, tt.facts.isAbandonmentCandidate(7, "i", target))
		})
	}
}

// TestRemainingAfterSharesOneBudgetAcrossTheSweep pins the arithmetic the
// sweep bounds itself with: each drop gets what the earlier ones left, a
// spent budget is a statement-budget outcome rather than an unbounded
// hand-off, and a caller-owned budget passes through unchanged.
func TestRemainingAfterSharesOneBudgetAcrossTheSweep(t *testing.T) {
	served := ConcurrentBudget{Overall: 10 * time.Second}

	left, err := served.remainingAfter(4 * time.Second)
	require.NoError(t, err)
	assert.Equal(t, ConcurrentBudget{Overall: 6 * time.Second}, left)

	_, err = served.remainingAfter(10 * time.Second)
	var budgetErr *BudgetError
	require.ErrorAs(t, err, &budgetErr)
	assert.Equal(t, CauseStatement, budgetErr.Cause)
	assert.Equal(t, served.Overall, budgetErr.Budget, "the outcome names the sweep's whole budget")

	_, err = served.remainingAfter(10*time.Second - time.Millisecond/2)
	require.ErrorAs(t, err, &budgetErr, "less than the server's granularity would disable the timeout, so it is spent")

	owned := ConcurrentBudget{CallerOwned: true}
	left, err = owned.remainingAfter(time.Hour)
	require.NoError(t, err)
	assert.Equal(t, owned, left)
}

// TestIsBoundedOutcomeRoutesEveryCancellationCause drives each way a drop
// can stop through the same chain dropQuarantinedIndex uses — the outcome
// classifier, the bounded-outcome routing, the verdict wrap for anything
// not bounded — and pins the code the sweep's caller reads. The three
// cancellation causes and the budget are the caller's own signals: none
// may come back wrapped as a verdict on the entry, because an entry whose
// drop was cancelled mid-wait is unchanged, not unproven.
func TestIsBoundedOutcomeRoutesEveryCancellationCause(t *testing.T) {
	budget := ConcurrentBudget{Overall: time.Minute}
	cancelled := &pgconn.PgError{Code: sqlstateQueryCanceled}
	live := t.Context()
	ended, cancel := context.WithCancel(t.Context())
	cancel()
	wrap := func(cleanup error) error {
		return &InvalidIndexError{Schema: "s", Index: "i", Table: "t", Cleanup: cleanup}
	}

	tests := []struct {
		name        string
		callerEnded bool
		err         error
		elapsed     time.Duration
		bounded     bool
		want        Code
	}{
		{name: "caller cancel, bare context error", callerEnded: true, err: context.Canceled, elapsed: time.Second, bounded: true, want: CodeCancelledByCaller},
		{name: "caller cancel, server 57014 arrived", callerEnded: true, err: cancelled, elapsed: time.Second, bounded: true, want: CodeCancelledByCaller},
		{name: "operator cancel under a live context", err: cancelled, elapsed: time.Second, bounded: true, want: CodeCancelledExternally},
		{name: "budget exhausted", err: cancelled, elapsed: time.Minute, bounded: true, want: CodeBudgetStatementExceeded},
		{name: "any other failure is a verdict on the entry", err: errors.New("server closed the connection"), elapsed: time.Second, bounded: false, want: CodeInvalidIndexUnproven},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := live
			if tt.callerEnded {
				ctx = ended
			}
			outcome := asConcurrentBudgetError(ctx, tt.err, budget, tt.elapsed, "drop quarantined index")
			assert.Equal(t, tt.bounded, isBoundedOutcome(outcome))
			if !isBoundedOutcome(outcome) {
				outcome = wrap(outcome)
			}
			assert.Equal(t, tt.want, OutcomeCode(outcome))
		})
	}
}

// The name the recovery gives an abandoned entry marks it as pg-sprite's own
// debris; any other name, including one that only mentions the prefix, does not.
func TestIsQuarantinedIndex(t *testing.T) {
	assert.True(t, IsQuarantinedIndex(quarantineName(337820)))
	assert.False(t, IsQuarantinedIndex("events_name_key"))
	assert.False(t, IsQuarantinedIndex("old_pgsprite_abandoned_1"))
}
