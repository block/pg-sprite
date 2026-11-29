package executor_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/progress"
	"github.com/block/pg-sprite/pkg/schemadiff"
)

// The rename names an index, so the executor binds it to the preflighted
// table in the catalog, under that table's lock, rather than on the
// statement's text. Each case is a name the planner's facts could have
// vouched for that is no longer a plain index of the table when the lock is
// held: it renames nothing and fails with the permanent renamed-index-drift
// code. A plain index of the table renames.
func TestExecuteIndexRenameChecksTheIndexUnderTheTablesLock(t *testing.T) {
	pool, schema := newPool(t)
	_, err := pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %[1]s.users (
			id     int PRIMARY KEY,
			email  text NOT NULL,
			handle text NOT NULL,
			CONSTRAINT users_handle_key UNIQUE (handle)
		);
		CREATE INDEX users_email_idx ON %[1]s.users (email);
		CREATE TABLE %[1]s.orders (
			id int PRIMARY KEY,
			note text
		);
		CREATE INDEX orders_note_idx ON %[1]s.orders (note)`, schema))
	require.NoError(t, err)
	pt := mustPreflight(t, pool, schema, "users")

	refused := []struct {
		name string
		sql  string
	}{
		// The index behind a unique constraint: the rename would rename
		// the constraint with it.
		{"index backs a constraint", "ALTER INDEX %[1]s.users_handle_key RENAME TO users_username_key"},
		// An index of another table: the preflight proof is for users.
		{"index of another table", "ALTER INDEX %[1]s.orders_note_idx RENAME TO orders_memo_idx"},
		// A table: ALTER INDEX ... RENAME would rename it.
		{"name is a table", "ALTER INDEX %[1]s.users RENAME TO accounts"},
	}
	for _, tc := range refused {
		t.Run(tc.name, func(t *testing.T) {
			st := mustParse(t, fmt.Sprintf(tc.sql, schema))
			err := executor.ExecuteIndexRename(t.Context(), pool, pt, st, budget, executor.DefaultRetryPolicy())
			require.ErrorIs(t, err, executor.ErrRenamedIndexDrift)
			assert.Equal(t, executor.CodeRenamedIndexDrift, executor.OutcomeCode(err))
		})
	}
	var names []string
	rows, err := pool.Query(t.Context(), `SELECT relname FROM pg_class WHERE relnamespace = $1::regnamespace ORDER BY relname`, schema)
	require.NoError(t, err)
	defer rows.Close()
	for rows.Next() {
		var n string
		require.NoError(t, rows.Scan(&n))
		names = append(names, n)
	}
	require.NoError(t, rows.Err())
	assert.Equal(t, []string{"orders", "orders_note_idx", "orders_pkey", "users", "users_email_idx", "users_handle_key", "users_pkey"},
		names, "no refused rename may have renamed anything")

	t.Run("plain index of the table", func(t *testing.T) {
		st := mustParse(t, fmt.Sprintf("ALTER INDEX %s.users_email_idx RENAME TO users_contact_email_idx", schema))
		require.NoError(t, executor.ExecuteIndexRename(t.Context(), pool, pt, st, budget, executor.DefaultRetryPolicy()))
		var n int
		require.NoError(t, pool.QueryRow(t.Context(),
			`SELECT count(*) FROM pg_class WHERE relnamespace = $1::regnamespace AND relname = 'users_contact_email_idx'`, schema).Scan(&n))
		assert.Equal(t, 1, n)
	})
}

// ALTER INDEX ... RENAME locks only the index it renames, never the index's
// table, so the table's lock does not hold the name the statement carries
// still between the check and the rename. Here another session renames the
// checked index away, so the rename waits on that index's lock; it then
// gives the freed name to another table's primary-key index and commits.
// The waiting rename resolves the name again and renames that index, and
// with it the constraint. The executor confirms, after the rename and
// before its commit, that the index carrying the new name is the one it
// checked, so the attempt rolls back with renamed-index-drift and the other
// table's constraint keeps the name the other session gave it.
func TestExecuteIndexRenameRefusesANameMovedToAnotherIndexMidRename(t *testing.T) {
	pool, schema := newPool(t)
	_, err := pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %[1]s.users (
			id    int PRIMARY KEY,
			email text NOT NULL
		);
		CREATE INDEX users_email_idx ON %[1]s.users (email);
		CREATE TABLE %[1]s.orders (
			id int PRIMARY KEY
		)`, schema))
	require.NoError(t, err)
	pt := mustPreflight(t, pool, schema, "users")

	mover, err := pool.Begin(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { _ = mover.Rollback(context.WithoutCancel(t.Context())) })
	_, err = mover.Exec(t.Context(), fmt.Sprintf("ALTER INDEX %s.users_email_idx RENAME TO users_email_old_idx", schema))
	require.NoError(t, err)

	// A lock budget long enough that the rename is still waiting when the
	// other session commits, and one attempt, so a lock timeout surfaces
	// as itself instead of a retry whose check would refuse on its own.
	waitBudget := executor.Budget{LockTimeout: 30 * time.Second, StatementTimeout: time.Minute}
	oneAttempt := executor.RetryPolicy{MaxAttempts: 1, InitialBackoff: 100 * time.Millisecond, MaxBackoff: time.Second}
	st := mustParse(t, fmt.Sprintf("ALTER INDEX %s.users_email_idx RENAME TO users_contact_email_idx", schema))
	done := make(chan error, 1)
	go func() {
		done <- executor.ExecuteIndexRename(t.Context(), pool, pt, st, waitBudget, oneAttempt)
	}()
	waitForRenameLockWait(t, pool, mover)
	_, err = mover.Exec(t.Context(), fmt.Sprintf("ALTER INDEX %s.orders_pkey RENAME TO users_email_idx", schema))
	require.NoError(t, err)
	require.NoError(t, mover.Commit(t.Context()))

	select {
	case err := <-done:
		require.ErrorIs(t, err, executor.ErrRenamedIndexDrift)
		assert.Equal(t, executor.CodeRenamedIndexDrift, executor.OutcomeCode(err))
	case <-time.After(30 * time.Second):
		t.Fatal("the waiting rename must return once the other session commits")
	}
	var conname string
	require.NoError(t, pool.QueryRow(t.Context(),
		`SELECT conname FROM pg_constraint WHERE conrelid = $1::regclass AND contype = 'p'`,
		schema+".orders").Scan(&conname))
	assert.Equal(t, "users_email_idx", conname, "the other table's constraint keeps the name the other session gave it")
	var indexName string
	require.NoError(t, pool.QueryRow(t.Context(),
		`SELECT c.relname FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid
		  WHERE i.indrelid = $1::regclass AND NOT i.indisprimary`,
		schema+".users").Scan(&indexName))
	assert.Equal(t, "users_email_old_idx", indexName, "the checked index keeps the name the other session gave it")
}

// An unqualified index name resolves on the attempt's search_path, which
// holds the proof's schema alone: an index's schema is always its table's,
// so no other schema can supply the name. Here another session renames the
// checked index to exactly the statement's new name while the rename waits
// on its lock, and public holds an index of another table under the old
// name. Were public on the path, the waiting rename would resolve the old
// name there and rename that index, and the index carrying the new name in
// the proof's schema would be the checked one, so the check after the
// rename could not tell. The name resolves nowhere instead: the rename
// fails and the public index keeps its name.
func TestExecuteIndexRenameResolvesAnUnqualifiedNameInTheProofsSchemaOnly(t *testing.T) {
	pool, schema := newPool(t)
	// public is shared by every test on the server, so its names carry
	// the throwaway schema's name to stay unique.
	oldName := schema + "_email_idx"
	newName := schema + "_contact_email_idx"
	otherTable := pgx.Identifier{"public", schema + "_orders"}.Sanitize()
	_, err := pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %[1]s.users (
			id    int PRIMARY KEY,
			email text NOT NULL
		);
		CREATE INDEX %[2]s ON %[1]s.users (email);
		CREATE TABLE %[3]s (
			id int,
			CONSTRAINT %[2]s PRIMARY KEY (id)
		)`, schema, oldName, otherTable))
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := pool.Exec(context.WithoutCancel(t.Context()), "DROP TABLE IF EXISTS "+otherTable)
		if err != nil {
			t.Logf("drop %s: %v", otherTable, err)
		}
	})
	pt := mustPreflight(t, pool, schema, "users")

	mover, err := pool.Begin(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { _ = mover.Rollback(context.WithoutCancel(t.Context())) })
	_, err = mover.Exec(t.Context(), fmt.Sprintf("ALTER INDEX %s.%s RENAME TO %s", schema, oldName, newName))
	require.NoError(t, err)

	waitBudget := executor.Budget{LockTimeout: 30 * time.Second, StatementTimeout: time.Minute}
	oneAttempt := executor.RetryPolicy{MaxAttempts: 1, InitialBackoff: 100 * time.Millisecond, MaxBackoff: time.Second}
	st := mustParse(t, fmt.Sprintf("ALTER INDEX %s RENAME TO %s", oldName, newName))
	done := make(chan error, 1)
	go func() {
		done <- executor.ExecuteIndexRename(t.Context(), pool, pt, st, waitBudget, oneAttempt)
	}()
	waitForRenameLockWait(t, pool, mover)
	require.NoError(t, mover.Commit(t.Context()))

	select {
	case err := <-done:
		var pgErr *pgconn.PgError
		require.ErrorAs(t, err, &pgErr)
		assert.Equal(t, "42P01", pgErr.Code, "undefined_table: the old name resolves nowhere on the proof's schema")
	case <-time.After(30 * time.Second):
		t.Fatal("the waiting rename must return once the other session commits")
	}
	var conname string
	require.NoError(t, pool.QueryRow(t.Context(),
		`SELECT conname FROM pg_constraint WHERE conrelid = $1::regclass AND contype = 'p'`, otherTable).Scan(&conname))
	assert.Equal(t, oldName, conname, "the public table's constraint keeps its name")
}

// A caller that tracks progress runs a plain index rename as one
// optimistic step: the index renames, and the tracker reports the exact
// statement, the one attempt, and a finished phase.
func TestExecuteIndexRenameWithProgressRenamesAPlainIndex(t *testing.T) {
	pool, schema := newPool(t)
	_, err := pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %[1]s.users (
			id    int PRIMARY KEY,
			email text NOT NULL
		);
		CREATE INDEX users_email_idx ON %[1]s.users (email)`, schema))
	require.NoError(t, err)
	pt := mustPreflight(t, pool, schema, "users")
	tracker, err := progress.NewTracker(progress.WallClock{})
	require.NoError(t, err)

	sql := fmt.Sprintf("ALTER INDEX %s.users_email_idx RENAME TO users_contact_email_idx", schema)
	require.NoError(t, executor.ExecuteIndexRenameWithProgress(t.Context(), pool, pt, mustParse(t, sql),
		budget, executor.DefaultRetryPolicy(), tracker))

	assert.Equal(t, []string{"users", "users_contact_email_idx", "users_pkey"}, relationNames(t, pool, schema))
	requireOneStepSnapshot(t, tracker, progress.PhaseFinished, progress.OperationOptimistic, sql, 1)
}

// A planned rename carries the definition the plan matched the index by.
// When the unique index the plan saw was replaced since planning by a
// non-unique one under the same name, the rename would give the desired
// unique index's name to an index that rejects nothing, so it fails with
// the permanent renamed-index-drift code and renames nothing. The index
// as planned renames.
func TestExecutePlannedIndexRenameWithProgressChecksTheDefinition(t *testing.T) {
	pool, schema := newPool(t)
	_, err := pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %[1]s.users (
			id    int PRIMARY KEY,
			email text NOT NULL
		);
		CREATE UNIQUE INDEX users_email_uq ON %[1]s.users (email)`, schema))
	require.NoError(t, err)
	pt := mustPreflight(t, pool, schema, "users")
	planned := schemadiff.IndexRename{Index: "users_email_uq", Def: "CREATE UNIQUE INDEX users_email_uq ON users USING btree (email)"}
	sql := fmt.Sprintf("ALTER INDEX %s.users_email_uq RENAME TO users_email_key_uq", schema)
	rename := func(t *testing.T, planned schemadiff.IndexRename) error {
		t.Helper()
		tracker, err := progress.NewTracker(progress.WallClock{})
		require.NoError(t, err)
		return executor.ExecutePlannedIndexRenameWithProgress(t.Context(), pool, pt, mustParse(t, sql),
			budget, executor.DefaultRetryPolicy(), planned, tracker)
	}

	t.Run("a statement that renames another index", func(t *testing.T) {
		err := rename(t, schemadiff.IndexRename{Index: "users_other_uq", Def: planned.Def})
		require.ErrorIs(t, err, executor.ErrInvariantViolation)
	})

	t.Run("the index was replaced by a non-unique one", func(t *testing.T) {
		_, err := pool.Exec(t.Context(), fmt.Sprintf(`
			DROP INDEX %[1]s.users_email_uq;
			CREATE INDEX users_email_uq ON %[1]s.users (email)`, schema))
		require.NoError(t, err)
		err = rename(t, planned)
		require.ErrorIs(t, err, executor.ErrRenamedIndexDrift)
		assert.Equal(t, executor.CodeRenamedIndexDrift, executor.OutcomeCode(err))
		assert.Contains(t, err.Error(), `is now "CREATE INDEX users_email_uq ON users USING btree (email)"`)
		assert.Equal(t, []string{"users", "users_email_uq", "users_pkey"}, relationNames(t, pool, schema), "nothing was renamed")
	})

	t.Run("the index as planned renames", func(t *testing.T) {
		_, err := pool.Exec(t.Context(), fmt.Sprintf(`
			DROP INDEX %[1]s.users_email_uq;
			CREATE UNIQUE INDEX users_email_uq ON %[1]s.users (email)`, schema))
		require.NoError(t, err)
		require.NoError(t, rename(t, planned))
		assert.Equal(t, []string{"users", "users_email_key_uq", "users_pkey"}, relationNames(t, pool, schema))
	})
}

// The progress-tracked rename runs the same check under the table's lock
// as ExecuteIndexRename: an index that came to back a unique constraint
// after planning would rename the constraint with it, so the rename fails
// with the permanent renamed-index-drift code, renames nothing, and the
// tracker records the failure against the statement.
func TestExecuteIndexRenameWithProgressRefusesAnIndexThatNowBacksAConstraint(t *testing.T) {
	pool, schema := newPool(t)
	_, err := pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %[1]s.users (
			id    int PRIMARY KEY,
			email text NOT NULL
		);
		CREATE UNIQUE INDEX users_email_idx ON %[1]s.users (email)`, schema))
	require.NoError(t, err)
	pt := mustPreflight(t, pool, schema, "users")
	tracker, err := progress.NewTracker(progress.WallClock{})
	require.NoError(t, err)

	// After planning, another session attaches a unique constraint to the
	// index; the constraint takes the index's name.
	_, err = pool.Exec(t.Context(), fmt.Sprintf(
		"ALTER TABLE %s.users ADD CONSTRAINT users_email_idx UNIQUE USING INDEX users_email_idx", schema))
	require.NoError(t, err)

	sql := fmt.Sprintf("ALTER INDEX %s.users_email_idx RENAME TO users_contact_email_idx", schema)
	err = executor.ExecuteIndexRenameWithProgress(t.Context(), pool, pt, mustParse(t, sql),
		budget, executor.DefaultRetryPolicy(), tracker)
	require.ErrorIs(t, err, executor.ErrRenamedIndexDrift)
	assert.Equal(t, executor.CodeRenamedIndexDrift, executor.OutcomeCode(err))
	assert.Equal(t, []string{"users", "users_email_idx", "users_pkey"}, relationNames(t, pool, schema),
		"the refused rename renamed nothing")
	requireOneStepSnapshot(t, tracker, progress.PhaseFailed, progress.OperationOptimistic, sql, 1)
}

// The progress-tracked rename runs only ALTER INDEX ... RENAME TO: any
// other statement is refused as an invariant violation before any attempt
// runs, so the index is not built and the tracker observed no attempt.
func TestExecuteIndexRenameWithProgressRefusesAStatementThatIsNotAnIndexRename(t *testing.T) {
	pool, schema := newPool(t)
	_, err := pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %[1]s.users (
			id    int PRIMARY KEY,
			email text NOT NULL
		)`, schema))
	require.NoError(t, err)
	pt := mustPreflight(t, pool, schema, "users")
	tracker, err := progress.NewTracker(progress.WallClock{})
	require.NoError(t, err)

	sql := fmt.Sprintf("CREATE INDEX users_email_idx ON %s.users (email)", schema)
	err = executor.ExecuteIndexRenameWithProgress(t.Context(), pool, pt, mustParse(t, sql),
		budget, executor.DefaultRetryPolicy(), tracker)
	require.ErrorIs(t, err, executor.ErrInvariantViolation)
	assert.Equal(t, []string{"users", "users_pkey"}, relationNames(t, pool, schema), "nothing ran")
	requireOneStepSnapshot(t, tracker, progress.PhaseFailed, progress.OperationOptimistic, sql, 0)
}

// A consumer that runs each planned statement through the native executor
// gets an index rename the same treatment: ExecuteNativeWithProgress hands
// ALTER INDEX ... RENAME TO to the index-rename path, which binds it to the
// preflighted table in the catalog. A unique index renames and keeps its
// definition, and an index that now backs a constraint is refused with the
// renamed-index-drift code, renaming nothing.
func TestExecuteNativeWithProgressRunsAnIndexRename(t *testing.T) {
	setup := func(t *testing.T) (*pgxpool.Pool, string) {
		t.Helper()
		pool, schema := newPool(t)
		_, err := pool.Exec(t.Context(), fmt.Sprintf(`
			CREATE TABLE %[1]s.users (
				id    int PRIMARY KEY,
				email text NOT NULL
			);
			CREATE UNIQUE INDEX users_email_uq ON %[1]s.users (lower(email))`, schema))
		require.NoError(t, err)
		return pool, schema
	}

	t.Run("a unique index renames", func(t *testing.T) {
		pool, schema := setup(t)
		tracker, err := progress.NewTracker(progress.WallClock{})
		require.NoError(t, err)
		sql := fmt.Sprintf("ALTER INDEX %s.users_email_uq RENAME TO users_email_lower_uq", schema)
		require.NoError(t, executor.ExecuteNativeWithProgress(t.Context(), pool, mustPreflight(t, pool, schema, "users"),
			mustParse(t, sql), budget, executor.DefaultRetryPolicy(), tracker))
		assert.Equal(t, []string{"users", "users_email_lower_uq", "users_pkey"}, relationNames(t, pool, schema))
		var def string
		require.NoError(t, pool.QueryRow(t.Context(), `SELECT pg_get_indexdef(format('%I.users_email_lower_uq', $1::text)::regclass)`, schema).Scan(&def))
		assert.Contains(t, def, "CREATE UNIQUE INDEX users_email_lower_uq")
		assert.Contains(t, def, "lower(email)")
		requireOneStepSnapshot(t, tracker, progress.PhaseFinished, progress.OperationOptimistic, sql, 1)
	})

	t.Run("an index that now backs a constraint is refused", func(t *testing.T) {
		pool, schema := setup(t)
		_, err := pool.Exec(t.Context(), fmt.Sprintf(`
			CREATE UNIQUE INDEX users_email_key ON %[1]s.users (email);
			ALTER TABLE %[1]s.users ADD CONSTRAINT users_email_key UNIQUE USING INDEX users_email_key`, schema))
		require.NoError(t, err)
		tracker, err := progress.NewTracker(progress.WallClock{})
		require.NoError(t, err)
		sql := fmt.Sprintf("ALTER INDEX %s.users_email_key RENAME TO users_email_uniq", schema)
		err = executor.ExecuteNativeWithProgress(t.Context(), pool, mustPreflight(t, pool, schema, "users"),
			mustParse(t, sql), budget, executor.DefaultRetryPolicy(), tracker)
		require.ErrorIs(t, err, executor.ErrRenamedIndexDrift)
		assert.Equal(t, executor.CodeRenamedIndexDrift, executor.OutcomeCode(err))
		assert.Contains(t, relationNames(t, pool, schema), "users_email_key", "the refused rename renamed nothing")
	})
}

// relationNames lists every relation in schema by name, in name order.
func relationNames(t *testing.T, pool *pgxpool.Pool, schema string) []string {
	t.Helper()
	rows, err := pool.Query(t.Context(),
		`SELECT relname FROM pg_class WHERE relnamespace = $1::regnamespace ORDER BY relname`, schema)
	require.NoError(t, err)
	names, err := pgx.CollectRows(rows, pgx.RowTo[string])
	require.NoError(t, err)
	return names
}

// waitForRenameLockWait waits until a session is waiting on a lock the
// holder's transaction holds: the rename under test, since nothing else
// touches this test's index. Naming the holder keeps another test's rename
// on the shared server from satisfying the wait.
func waitForRenameLockWait(t *testing.T, pool *pgxpool.Pool, holder pgx.Tx) {
	t.Helper()
	require.Eventually(t, func() bool {
		waiting, err := testutil.BlockedBy(t.Context(), pool, holder.Conn().PgConn().PID())
		return err == nil && waiting
	}, 30*time.Second, 25*time.Millisecond, "the rename must be waiting on the index's lock")
}

// A planned rename of a partitioned index renames, in the same transaction,
// every partition index that carries the name the partitioned index build
// derives from the old name, so the tree keeps the names a later build
// under the new name expects. That holds for a declarative rename as much
// as for a replacement's. A partition index under a name of its own keeps
// it. When another relation already holds a derived name, the rename fails
// with the permanent renamed-index-drift code and renames nothing, not even
// the parent; once that name is freed the rename runs.
func TestExecutePlannedIndexRenameRenamesThePartitionIndexesWithTheirParent(t *testing.T) {
	pool, schema := newPool(t)
	_, err := pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %[1]s.orders (a int NOT NULL, region text NOT NULL) PARTITION BY LIST (region);
		CREATE TABLE %[1]s.orders_us PARTITION OF %[1]s.orders FOR VALUES IN ('us');
		CREATE TABLE %[1]s.orders_eu PARTITION OF %[1]s.orders FOR VALUES IN ('eu');
		CREATE UNIQUE INDEX orders_a_uq ON ONLY %[1]s.orders (a, region);
		CREATE UNIQUE INDEX orders_eu_own ON %[1]s.orders_eu (a, region);
		ALTER INDEX %[1]s.orders_a_uq ATTACH PARTITION %[1]s.orders_eu_own`, schema))
	require.NoError(t, err)
	var usOID uint32
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT to_regclass($1)::oid`, schema+".orders_us").Scan(&usOID))
	derived := func(index string) string { return fmt.Sprintf("%s_p%d", index, usOID) }
	_, err = pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE UNIQUE INDEX %[2]s ON %[1]s.orders_us (a, region);
		ALTER INDEX %[1]s.orders_a_uq ATTACH PARTITION %[1]s.%[2]s`, schema, derived("orders_a_uq")))
	require.NoError(t, err)

	pt := mustPreflight(t, pool, schema, "orders")
	planned := schemadiff.IndexRename{Index: "orders_a_uq", Def: "CREATE UNIQUE INDEX orders_a_uq ON ONLY orders USING btree (a, region)"}
	sql := fmt.Sprintf("ALTER INDEX %s.orders_a_uq RENAME TO orders_a_region_uq", schema)
	rename := func(t *testing.T) error {
		t.Helper()
		tracker, err := progress.NewTracker(progress.WallClock{})
		require.NoError(t, err)
		return executor.ExecutePlannedIndexRenameWithProgress(t.Context(), pool, pt, mustParse(t, sql),
			budget, executor.DefaultRetryPolicy(), planned, tracker)
	}

	t.Run("another relation holds a derived name", func(t *testing.T) {
		_, err := pool.Exec(t.Context(), fmt.Sprintf(`
			CREATE TABLE %[1]s.other (a int);
			CREATE INDEX %[2]s ON %[1]s.other (a)`, schema, derived("orders_a_region_uq")))
		require.NoError(t, err)
		err = rename(t)
		require.ErrorIs(t, err, executor.ErrRenamedIndexDrift)
		assert.Equal(t, executor.CodeRenamedIndexDrift, executor.OutcomeCode(err))
		assert.Contains(t, err.Error(), "another relation already holds that name; nothing was renamed")
		names := relationNames(t, pool, schema)
		assert.Contains(t, names, "orders_a_uq", "the parent keeps its name")
		assert.Contains(t, names, derived("orders_a_uq"), "the partition index keeps its name")
	})

	t.Run("the derived name is free", func(t *testing.T) {
		_, err := pool.Exec(t.Context(), fmt.Sprintf(`DROP TABLE %s.other`, schema))
		require.NoError(t, err)
		require.NoError(t, rename(t))
		assert.ElementsMatch(t, []string{"orders", "orders_a_region_uq", "orders_eu", "orders_eu_own", "orders_us", derived("orders_a_region_uq")},
			relationNames(t, pool, schema))
	})
}
