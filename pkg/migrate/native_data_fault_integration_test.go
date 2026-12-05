package migrate_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/migrate"
	"github.com/block/pg-sprite/pkg/verdict"
)

// collisionDeadline bounds the wait for the rename to block on the other
// session's uncommitted relation of the same name.
const collisionDeadline = 10 * time.Second

func nativeDataFaultPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	url := testutil.StartPostgres(t)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	return pool
}

// SET NOT NULL runs natively as a NOT VALID CHECK, its VALIDATE CONSTRAINT,
// the SET NOT NULL, and the CHECK's drop. A null row fails the validation
// with the server's check_violation naming the table, so the verdict is the
// permanent data-fault on the validate step: every rerun meets the same
// null until it is corrected. Once it is, the same statement runs again
// and the column ends NOT NULL.
func TestRunReportsSetNotNullOverNullRowsAsADataFault(t *testing.T) {
	pool := nativeDataFaultPool(t)
	schema := testutil.NewSchema(t, pool)
	_, err := pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %[1]s.accounts (
			id    int PRIMARY KEY,
			email text
		);
		INSERT INTO %[1]s.accounts VALUES (1, 'a@example.com'), (2, NULL)`, schema))
	require.NoError(t, err)
	sql := fmt.Sprintf(`ALTER TABLE %s.accounts ALTER COLUMN email SET NOT NULL`, schema)

	v, err := migrate.Run(t.Context(), pool, parseOne(t, sql), runOptions())
	require.Error(t, err)
	pgErr, ok := errors.AsType[*pgconn.PgError](err)
	require.True(t, ok, "the server's error rides in the chain: %v", err)
	assert.Equal(t, "23514", pgErr.Code)
	assert.Equal(t, schema, pgErr.SchemaName, "the violation names the target's schema")
	assert.Equal(t, "accounts", pgErr.TableName, "the violation names the target table")
	assert.Equal(t, verdict.OutcomeFailed, v.Outcome)
	assert.Equal(t, string(executor.CodeDataFault), v.Code)
	assert.True(t, executor.Code(v.Code).Permanent(), "a retry of the same statement meets the same null row")
	assert.False(t, v.Abandoned, "a native step has no copy-and-swap run to abandon")
	assert.Equal(t, 2, v.FailedStep, "the VALIDATE CONSTRAINT step is the second of the four")
	assert.Contains(t, v.FailedStepSQL, "VALIDATE CONSTRAINT")
	assert.Equal(t, "23514", v.SQLState)
	require.Len(t, v.ExecutedSQL, 1, "the NOT VALID scaffold committed before the validation failed")

	_, err = pool.Exec(t.Context(), fmt.Sprintf(`UPDATE %s.accounts SET email = 'b@example.com' WHERE id = 2`, schema))
	require.NoError(t, err)
	v, err = migrate.Run(t.Context(), pool, parseOne(t, sql), runOptions())
	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeExecuted, v.Outcome, v.Detail)
	var notNull bool
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT attnotnull
		FROM pg_attribute
		WHERE attrelid = ($1 || '.accounts')::regclass
		AND attname = 'email'`, schema).Scan(&notNull))
	assert.True(t, notNull, "the rerun after the rows were corrected set the column NOT NULL")
	var checks int
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT count(*)
		FROM pg_constraint
		WHERE conrelid = ($1 || '.accounts')::regclass
		AND contype = 'c'`, schema).Scan(&checks))
	assert.Zero(t, checks, "the rerun took up the first run's NOT VALID CHECK and dropped it")
}

// ADD CONSTRAINT ... CHECK runs natively as the CHECK added NOT VALID, then
// its VALIDATE CONSTRAINT over the existing rows. Here the expression
// divides by qty and one row holds a zero, so the validation raises
// division_by_zero, which names no relation. The validation evaluates only
// rows, so the verdict is still the permanent data-fault on that step:
//
//	ALTER TABLE orders ADD CONSTRAINT orders_ratio_check CHECK (100 / qty > 0)
func TestRunReportsACheckRaisingOnARowAtValidationAsADataFault(t *testing.T) {
	pool := nativeDataFaultPool(t)
	schema := testutil.NewSchema(t, pool)
	_, err := pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %[1]s.orders (
			id  int PRIMARY KEY,
			qty int NOT NULL
		);
		INSERT INTO %[1]s.orders VALUES (1, 4), (2, 0)`, schema))
	require.NoError(t, err)
	sql := fmt.Sprintf(`ALTER TABLE %s.orders ADD CONSTRAINT orders_ratio_check CHECK (100 / qty > 0)`, schema)

	v, err := migrate.Run(t.Context(), pool, parseOne(t, sql), runOptions())
	require.Error(t, err)
	pgErr, ok := errors.AsType[*pgconn.PgError](err)
	require.True(t, ok, "the server's error rides in the chain: %v", err)
	assert.Equal(t, "22012", pgErr.Code)
	assert.Empty(t, pgErr.TableName, "the server names no relation for an expression's error")
	assert.Equal(t, verdict.OutcomeFailed, v.Outcome)
	assert.Equal(t, string(executor.CodeDataFault), v.Code)
	assert.True(t, executor.Code(v.Code).Permanent(), "a retry of the same statement meets the same zero")
	assert.Contains(t, v.FailedStepSQL, "VALIDATE CONSTRAINT")
}

// A rename that another session beats to the new name collides in
// pg_class's unique name index: the other session's CREATE TABLE is
// uncommitted when the rename checks the name, so the rename waits on it
// and gets a unique violation once it commits. The violation names
// pg_catalog.pg_class, not the table's rows, so it is not a data fault: it
// stays execution-failed, which is not permanent.
func TestRunReportsACatalogNameCollisionAsExecutionFailed(t *testing.T) {
	pool := nativeDataFaultPool(t)
	schema := testutil.NewSchema(t, pool)
	_, err := pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %[1]s.users (
			id    int PRIMARY KEY,
			email text NOT NULL
		);
		CREATE INDEX users_email_idx ON %[1]s.users (email)`, schema))
	require.NoError(t, err)

	holder, err := pool.Begin(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 5*time.Second)
		defer cancel()
		if err := holder.Rollback(ctx); !errors.Is(err, pgx.ErrTxClosed) {
			assert.NoError(t, err)
		}
	})
	_, err = holder.Exec(t.Context(), fmt.Sprintf(`CREATE TABLE %s.users_contact_idx (id int)`, schema))
	require.NoError(t, err)
	var holderPID int32
	require.NoError(t, holder.QueryRow(t.Context(), `SELECT pg_backend_pid()`).Scan(&holderPID))

	opts := runOptions()
	// The rename's wait on the holder is a lock wait, so the lock budget
	// must outlast the commit below; one attempt keeps a retry from
	// meeting the committed name instead.
	opts.Budget.Brief.LockTimeout = collisionDeadline
	opts.Budget.Brief.StatementTimeout = 2 * collisionDeadline
	opts.Retry.MaxAttempts = 1
	type outcome struct {
		v   verdict.Verdict
		err error
	}
	done := make(chan outcome, 1)
	st := parseOne(t, fmt.Sprintf(`ALTER INDEX %s.users_email_idx RENAME TO users_contact_idx`, schema))
	go func() {
		v, err := migrate.Run(t.Context(), pool, st, opts)
		done <- outcome{v: v, err: err}
	}()
	require.Eventually(t, func() bool {
		var blocked bool
		err := pool.QueryRow(t.Context(), `SELECT EXISTS (
			SELECT 1 FROM pg_stat_activity
			WHERE $1 = ANY (pg_blocking_pids(pid)))`, holderPID).Scan(&blocked)
		return err == nil && blocked
	}, collisionDeadline, 10*time.Millisecond, "the rename did not wait on the holder's uncommitted name")
	require.NoError(t, holder.Commit(t.Context()))

	var got outcome
	select {
	case got = <-done:
	case <-time.After(2 * collisionDeadline):
		require.FailNow(t, "the rename did not return after the holder committed")
	}
	require.Error(t, got.err)
	pgErr, ok := errors.AsType[*pgconn.PgError](got.err)
	require.True(t, ok, "the server's error rides in the chain: %v", got.err)
	assert.Equal(t, "23505", pgErr.Code)
	assert.Equal(t, "pg_catalog", pgErr.SchemaName)
	assert.Equal(t, "pg_class", pgErr.TableName)
	assert.Equal(t, verdict.OutcomeFailed, got.v.Outcome)
	assert.Equal(t, string(executor.CodeExecutionFailed), got.v.Code, "a catalog collision is not the table's rows")
	assert.False(t, executor.Code(got.v.Code).Permanent())
}
