package migrate_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/diffplan"
	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/migrate"
	"github.com/block/pg-sprite/pkg/schemadiff"
	"github.com/block/pg-sprite/pkg/verdict"
)

// The tests here run foreign keys from a table in the target schema into a
// users table in a second schema no plan manages, such as a hosting
// platform's auth schema, and hold that users table with a writer, as the
// platform's own traffic would, while the run adds or drops the key.

// foreignSchemaFixture returns a pool, a fresh target schema holding an
// orders table with rows for users 1 and 2, and a second schema holding
// that users table.
func foreignSchemaFixture(t *testing.T) (*pgxpool.Pool, string, string) {
	t.Helper()
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: testutil.StartPostgres(t)})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	schema := testutil.NewSchema(t, pool)
	auth := testutil.NewSchema(t, pool)
	_, err = pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %[2]s.users (id bigint PRIMARY KEY, note text);
		INSERT INTO %[2]s.users VALUES (1, ''), (2, '');
		CREATE TABLE %[1]s.orders (id bigint PRIMARY KEY, user_id bigint NOT NULL);
		INSERT INTO %[1]s.orders VALUES (10, 1), (11, 2)`, schema, auth))
	require.NoError(t, err)
	return pool, schema, auth
}

// ordersIntoUsers is the desired orders file with its key into the users
// table in the auth schema.
func ordersIntoUsers(auth string) string {
	return fmt.Sprintf(`
CREATE TABLE orders (
    id bigint PRIMARY KEY,
    user_id bigint NOT NULL REFERENCES %s.users (id)
);`, auth)
}

const ordersWithoutKey = `CREATE TABLE orders (id bigint PRIMARY KEY, user_id bigint NOT NULL);`

// holdUsersWriter opens a transaction that has updated a row of the users
// table, so it holds ROW EXCLUSIVE on it, which a foreign key into the
// table conflicts with, and returns the func that ends it.
func holdUsersWriter(t *testing.T, pool *pgxpool.Pool, auth string) func() {
	t.Helper()
	tx, err := pool.Begin(t.Context())
	require.NoError(t, err)
	_, err = tx.Exec(t.Context(), fmt.Sprintf("UPDATE %s.users SET note = note WHERE id = 1", auth))
	require.NoError(t, err)
	released := false
	release := func() {
		if released {
			return
		}
		released = true
		assert.NoError(t, tx.Rollback(context.WithoutCancel(t.Context())))
	}
	t.Cleanup(release)
	return release
}

// queuedLockOptions is a run policy whose attempts request their locks at
// once, under a short lock budget, and retry once.
func queuedLockOptions() migrate.Options {
	opts := runOptions()
	opts.Budget.Brief.LockTimeout = 200 * time.Millisecond
	opts.Retry = executor.RetryPolicy{MaxAttempts: 2, InitialBackoff: 50 * time.Millisecond, MaxBackoff: 100 * time.Millisecond}
	return opts
}

// ordersKeyExists reports whether orders_user_id_fkey exists.
func ordersKeyExists(t *testing.T, pool *pgxpool.Pool, schema string) bool {
	t.Helper()
	exists, _ := ordersForeignKeyValidated(t, pool, schema)
	return exists
}

// A foreign key into a schema the request lets the plan reach is added to
// the live table NOT VALID, then validated, and a second run plans nothing.
func TestRunDesiredAddsAForeignKeyIntoAnotherSchema(t *testing.T) {
	pool, schema, auth := foreignSchemaFixture(t)
	req := migrate.DesiredRequest{Schema: schema, Desired: parseDesired(t, ordersIntoUsers(auth)), ForeignKeySchemas: []string{auth}}

	res, err := migrate.RunDesired(t.Context(), pool, req, runOptions())
	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeExecuted, res.Outcome, res.Detail)
	assert.Equal(t, &migrate.Convergence{Status: migrate.ConvergenceVerified}, res.Convergence)
	require.Len(t, res.Plan.Statements, 1)
	assert.Equal(t, schemadiff.ChangeAddForeignKey, res.Plan.Statements[0].Kind)
	exists, validated := ordersForeignKeyValidated(t, pool, schema)
	assert.True(t, exists)
	assert.True(t, validated)
	_, err = pool.Exec(t.Context(), fmt.Sprintf("INSERT INTO %s.orders VALUES (12, 99)", schema))
	require.Error(t, err, "the key checks writes against the users table in the other schema")

	res, err = migrate.RunDesired(t.Context(), pool, req, runOptions())
	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeExecuted, res.Outcome)
	assert.Empty(t, res.Plan.Statements, "the converged table plans no statements")
}

// Without the referenced schema in the request, the run is refused before
// anything runs, as a file shape the plan does not take.
func TestRunDesiredRefusesAForeignKeyIntoASchemaTheRequestDoesNotList(t *testing.T) {
	pool, schema, auth := foreignSchemaFixture(t)
	res, err := migrate.RunDesired(t.Context(), pool, migrate.DesiredRequest{Schema: schema, Desired: parseDesired(t, ordersIntoUsers(auth))}, runOptions())
	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeRefused, res.Outcome)
	assert.Equal(t, verdict.ReasonUnsupportedStatement, res.Reason)
	assert.Equal(t, verdict.ClassByDesign, res.Class)
	assert.Contains(t, res.Detail, fmt.Sprintf("schema %q is not one this plan may reach (list it in ForeignKeySchemas, or pass --foreign-key-schema); nothing was planned or executed", auth))
	assert.Empty(t, res.Verdicts)
	assert.False(t, ordersKeyExists(t, pool, schema), "nothing was added")
}

// Adding the key takes SHARE ROW EXCLUSIVE on the users table in the other
// schema, which a writer there holds against. Each attempt waits only its
// lock budget, the run retries, and once its attempts run out it fails on
// the lock budget with nothing added, so the writer's table is never
// held behind a queued request for longer than one lock budget. Once the
// writer finishes, the same request runs.
func TestRunDesiredForeignKeyIntoAnotherSchemaIsBoundedByAWriterOnTheReferencedTable(t *testing.T) {
	pool, schema, auth := foreignSchemaFixture(t)
	req := migrate.DesiredRequest{Schema: schema, Desired: parseDesired(t, ordersIntoUsers(auth)), ForeignKeySchemas: []string{auth}}
	release := holdUsersWriter(t, pool, auth)

	start := time.Now()
	res, err := migrate.RunDesired(t.Context(), pool, req, queuedLockOptions())
	elapsed := time.Since(start)
	require.ErrorContains(t, err, "execution exceeded its lock budget (200ms) after 2 bounded attempts")
	assert.Equal(t, verdict.OutcomeFailed, res.Outcome, res.Detail)
	require.Len(t, res.Verdicts, 1)
	assert.Equal(t, string(executor.CodeBudgetLockExceeded), res.Verdicts[0].Code)
	assert.Less(t, elapsed, 5*time.Second, "the lock budget ended each wait")
	assert.False(t, ordersKeyExists(t, pool, schema), "nothing was added")

	release()
	res, err = migrate.RunDesired(t.Context(), pool, req, queuedLockOptions())
	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeExecuted, res.Outcome, res.Detail)
	assert.True(t, ordersKeyExists(t, pool, schema))
}

// With a wait outside the lock queue, the step waits for the writer on the
// users table in the other schema before requesting any lock, and a writer
// that outlasts the wait fails the step unattempted, naming the referenced
// table it held.
func TestRunDesiredForeignKeyIntoAnotherSchemaWaitsOutsideTheQueueForTheWriter(t *testing.T) {
	pool, schema, auth := foreignSchemaFixture(t)
	req := migrate.DesiredRequest{Schema: schema, Desired: parseDesired(t, ordersIntoUsers(auth)), ForeignKeySchemas: []string{auth}}
	holdUsersWriter(t, pool, auth)
	opts := runOptions()
	opts.Retry.HolderWait = time.Second

	res, err := migrate.RunDesired(t.Context(), pool, req, opts)
	var holderErr *executor.LingeringHolderError
	require.ErrorAs(t, err, &holderErr)
	assert.Equal(t, verdict.OutcomeFailed, res.Outcome)
	require.Len(t, res.Verdicts, 1)
	v := res.Verdicts[0]
	assert.Equal(t, string(executor.CodeBudgetLockExceeded), v.Code)
	require.NotNil(t, v.LockHolder)
	assert.Equal(t, auth+".users", v.LockHolder.Table)
	assert.Contains(t, v.Detail, "so the step did not request its lock and no reader or writer queued behind it")
	assert.False(t, ordersKeyExists(t, pool, schema), "nothing was added")
}

// reviewedForeignSchemaDrop plans the desired orders file without its key
// and returns the request a caller makes after reviewing that plan, with
// the destructive change on orders acknowledged.
func reviewedForeignSchemaDrop(t *testing.T, pool *pgxpool.Pool, schema, auth string) migrate.DesiredRequest {
	t.Helper()
	ds := parseDesired(t, ordersWithoutKey)
	report, err := diffplan.Plan(t.Context(), pool, diffplan.Request{Schema: schema, Desired: ds, ForeignKeySchemas: []string{auth}})
	require.NoError(t, err)
	require.Len(t, report.Statements, 1)
	require.Equal(t, schemadiff.ChangeDropForeignKey, report.Statements[0].Kind)
	return migrate.DesiredRequest{
		Schema:              schema,
		Desired:             ds,
		ForeignKeySchemas:   []string{auth},
		ExpectedFingerprint: report.Fingerprint,
		AllowDestructive:    schema + ".orders",
	}
}

// Dropping the key locks the users table in the other schema too, so the
// reverse path is bounded the same way: with a writer holding that table,
// each attempt waits only its lock budget, the run retries and is refused
// as budget-exceeded with the key in place. Once the writer finishes, the
// reviewed drop runs and a second run plans nothing.
func TestRunDesiredDropOfAForeignKeyIntoAnotherSchemaIsBoundedByAWriterOnTheReferencedTable(t *testing.T) {
	pool, schema, auth := foreignSchemaFixture(t)
	_, err := pool.Exec(t.Context(), fmt.Sprintf(
		"ALTER TABLE %s.orders ADD CONSTRAINT orders_user_id_fkey FOREIGN KEY (user_id) REFERENCES %s.users (id)", schema, auth))
	require.NoError(t, err)
	req := reviewedForeignSchemaDrop(t, pool, schema, auth)
	release := holdUsersWriter(t, pool, auth)

	start := time.Now()
	res, err := migrate.RunDesired(t.Context(), pool, req, queuedLockOptions())
	elapsed := time.Since(start)
	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeRefused, res.Outcome, res.Detail)
	assert.Equal(t, verdict.ReasonBudgetExceeded, res.Reason)
	assert.Equal(t, verdict.CauseLockBudget, res.Cause)
	require.Len(t, res.Verdicts, 1)
	assert.Equal(t, 2, res.Verdicts[0].Attempts, "the run retried the drop")
	assert.Less(t, elapsed, 5*time.Second, "the lock budget ended each wait")
	assert.True(t, ordersKeyExists(t, pool, schema), "the key stays")

	release()
	res, err = migrate.RunDesired(t.Context(), pool, req, queuedLockOptions())
	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeExecuted, res.Outcome, res.Detail)
	assert.False(t, ordersKeyExists(t, pool, schema), "the run dropped the key")

	res, err = migrate.RunDesired(t.Context(), pool, migrate.DesiredRequest{Schema: schema, Desired: req.Desired, ForeignKeySchemas: []string{auth}}, runOptions())
	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeExecuted, res.Outcome)
	assert.Empty(t, res.Plan.Statements, "the converged table plans no statements")
}

// Dropping the key takes ACCESS EXCLUSIVE on the users table in the other
// schema, though the statement names only orders. With a wait outside the
// lock queue, the step reads that table from the catalog and waits for a
// reader there before requesting any lock, so the reader's table is never
// held behind a queued request; a reader that outlasts the wait refuses the
// step unattempted, naming that table, and the key stays.
func TestRunDesiredDropOfAForeignKeyIntoAnotherSchemaWaitsOutsideTheQueueForAReader(t *testing.T) {
	pool, schema, auth := foreignSchemaFixture(t)
	_, err := pool.Exec(t.Context(), fmt.Sprintf(
		"ALTER TABLE %s.orders ADD CONSTRAINT orders_user_id_fkey FOREIGN KEY (user_id) REFERENCES %s.users (id)", schema, auth))
	require.NoError(t, err)
	req := reviewedForeignSchemaDrop(t, pool, schema, auth)
	reader, err := pool.Begin(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { _ = reader.Rollback(context.WithoutCancel(t.Context())) })
	_, err = reader.Exec(t.Context(), fmt.Sprintf("SELECT count(*) FROM %s.users", auth))
	require.NoError(t, err)
	opts := runOptions()
	opts.Retry.HolderWait = time.Second

	res, err := migrate.RunDesired(t.Context(), pool, req, opts)
	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeRefused, res.Outcome, res.Detail)
	assert.Equal(t, verdict.ReasonBudgetExceeded, res.Reason)
	assert.Equal(t, verdict.CauseLockBudget, res.Cause)
	require.Len(t, res.Verdicts, 1)
	v := res.Verdicts[0]
	require.NotNil(t, v.LockHolder)
	assert.Equal(t, auth+".users", v.LockHolder.Table)
	assert.Contains(t, v.Detail, "so the step did not request its lock and no reader or writer queued behind it")
	assert.True(t, ordersKeyExists(t, pool, schema), "the key stays")
}
