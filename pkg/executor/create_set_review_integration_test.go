package executor_test

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/progress"
	"github.com/block/pg-sprite/pkg/statement"
)

// createAccounts creates the live table schema.accounts with one row.
func createAccounts(t *testing.T, pool *pgxpool.Pool, schema string) {
	t.Helper()
	_, err := pool.Exec(t.Context(), fmt.Sprintf("CREATE TABLE %[1]s.accounts (id bigint PRIMARY KEY, n int NOT NULL DEFAULT 0); INSERT INTO %[1]s.accounts VALUES (1)",
		pgx.Identifier{schema}.Sanitize()))
	require.NoError(t, err)
}

// openAccountsWriter begins a transaction that updates schema.accounts and
// stays open, holding ROW EXCLUSIVE on the table the way a long write
// transaction does. It returns the backend PID.
func openAccountsWriter(t *testing.T, pool *pgxpool.Pool, schema string) int32 {
	t.Helper()
	writer, err := pool.Begin(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = writer.Rollback(context.WithoutCancel(t.Context()))
	})
	_, err = writer.Exec(t.Context(), fmt.Sprintf("UPDATE %s.accounts SET n = n + 1 WHERE id = 1", pgx.Identifier{schema}.Sanitize()))
	require.NoError(t, err)
	var pid int32
	require.NoError(t, writer.QueryRow(t.Context(), "SELECT pg_backend_pid()").Scan(&pid))
	return pid
}

// orderSetFiles is a new enum type, orders using it and referencing the live
// accounts table, and refunds referencing orders.
var orderSetFiles = struct{ types, tables []string }{
	types: []string{"CREATE TYPE order_status AS ENUM ('new', 'paid')"},
	tables: []string{
		`CREATE TABLE orders (
			id bigint PRIMARY KEY,
			status order_status NOT NULL,
			account_id bigint NOT NULL REFERENCES accounts (id)
		);`,
		`CREATE TABLE refunds (
			id bigint PRIMARY KEY,
			order_id bigint NOT NULL REFERENCES orders (id)
		);`,
	},
}

// assertNothingCreated checks that none of orderSetFiles' objects exist.
func assertNothingCreated(t *testing.T, pool *pgxpool.Pool, schema string) {
	t.Helper()
	_, _, exists := enumTypeState(t, pool, schema, "order_status")
	assert.False(t, exists, "order_status was never created")
	for _, name := range []string{"orders", "refunds"} {
		assert.False(t, relationExists(t, pool, schema, name), "%s was never created", name)
	}
}

// A foreign key that names the set's own schema, REFERENCES app.orders,
// orders its table after the one it references, as an unqualified one does,
// so a file listed before the table it references still runs after it.
func TestExecuteCreateSetOrdersAReferenceQualifiedWithTheSchema(t *testing.T) {
	pool, schema := newPool(t)
	set := createSetFor(t, pool, schema, nil, []string{
		fmt.Sprintf(`CREATE TABLE line_items (
			id bigint PRIMARY KEY,
			order_id bigint NOT NULL REFERENCES %s.orders (id)
		);`, pgx.Identifier{schema}.Sanitize()),
		`CREATE TABLE orders (id bigint PRIMARY KEY);`,
	})

	rep, err := executor.ExecuteCreateSet(t.Context(), pool, set, enumCreateBudget, enumCreateRetry)
	require.NoError(t, err)

	require.Len(t, rep.Statements, 2)
	assert.Contains(t, rep.Statements[0], "orders")
	assert.Contains(t, rep.Statements[1], "line_items")
	assert.True(t, relationExists(t, pool, schema, "line_items"))
}

// A table that references a live table holds SHARE ROW EXCLUSIVE on it until
// the commit, so it runs after every table that does not need to follow it,
// even one listed after it. A table that references it still runs after it.
func TestExecuteCreateSetRunsTablesThatReferenceALiveTableLate(t *testing.T) {
	pool, schema := newPool(t)
	createAccounts(t, pool, schema)

	t.Run("after unrelated tables", func(t *testing.T) {
		set := createSetFor(t, pool, schema, nil, []string{
			`CREATE TABLE invoices (id bigint PRIMARY KEY, account_id bigint REFERENCES accounts (id));`,
			`CREATE TABLE notes (id bigint PRIMARY KEY);`,
			`CREATE TABLE tags (id bigint PRIMARY KEY);`,
		})
		rep, err := executor.ExecuteCreateSet(t.Context(), pool, set, enumCreateBudget, enumCreateRetry)
		require.NoError(t, err)
		require.Len(t, rep.Statements, 3)
		assert.Contains(t, rep.Statements[0], "notes")
		assert.Contains(t, rep.Statements[1], "tags")
		assert.Contains(t, rep.Statements[2], "invoices")
	})

	t.Run("with a table that references it", func(t *testing.T) {
		set := createSetFor(t, pool, schema, nil, orderSetFiles.tables)
		set.Tables = append(set.Tables, createSetFor(t, pool, schema, nil, []string{`CREATE TABLE labels (id bigint PRIMARY KEY);`}).Tables...)
		_, err := pool.Exec(t.Context(), fmt.Sprintf("CREATE TYPE %s.order_status AS ENUM ('new')", pgx.Identifier{schema}.Sanitize()))
		require.NoError(t, err)
		rep, err := executor.ExecuteCreateSet(t.Context(), pool, set, enumCreateBudget, enumCreateRetry)
		require.NoError(t, err)
		require.Len(t, rep.Statements, 3)
		assert.Contains(t, rep.Statements[0], "labels")
		assert.Contains(t, rep.Statements[1], "orders")
		assert.Contains(t, rep.Statements[2], "refunds")
	})
}

// A name the set claims that the catalog already holds, here orders' primary
// key index on another table, refuses the set before anything runs.
func TestExecuteCreateSetRefusesAnOccupiedClaimedName(t *testing.T) {
	pool, schema := newPool(t)
	createAccounts(t, pool, schema)
	_, err := pool.Exec(t.Context(), fmt.Sprintf("CREATE TABLE %[1]s.other (v int); CREATE INDEX orders_pkey ON %[1]s.other (v)", pgx.Identifier{schema}.Sanitize()))
	require.NoError(t, err)
	set := createSetFor(t, pool, schema, orderSetFiles.types, orderSetFiles.tables)

	rep, err := executor.ExecuteCreateSet(t.Context(), pool, set, enumCreateBudget, enumCreateRetry)

	require.ErrorIs(t, err, executor.ErrCreateCollision)
	assert.ErrorContains(t, err, "orders_pkey")
	assert.Empty(t, rep.Statements)
	assertNothingCreated(t, pool, schema)
}

// shipments declares a column with addresses' row type, and addresses is a
// table of the same set. Until addresses exists the name can resolve to
// another type on the search path, so the column's type would follow the run
// order. The set is refused before any DDL, whichever order its files come in.
func TestExecuteCreateSetRefusesAColumnWithTheRowTypeOfAnotherTable(t *testing.T) {
	addresses := "CREATE TABLE addresses (id bigint PRIMARY KEY, line text NOT NULL);"
	shipments := "CREATE TABLE shipments (id bigint PRIMARY KEY, ship_to addresses);"
	for name, files := range map[string][]string{
		"referenced table first": {addresses, shipments},
		"referenced table last":  {shipments, addresses},
	} {
		t.Run(name, func(t *testing.T) {
			pool, schema := newPool(t)
			set := createSetFor(t, pool, schema, nil, files)

			rep, err := executor.ExecuteCreateSet(t.Context(), pool, set, enumCreateBudget, enumCreateRetry)

			require.ErrorIs(t, err, executor.ErrCreateSetRowTypeColumn)
			assert.ErrorContains(t, err, `table "shipments" has a column of type "addresses"`)
			assert.Empty(t, rep.Statements)
			assert.False(t, relationExists(t, pool, schema, "addresses"))
			assert.False(t, relationExists(t, pool, schema, "shipments"))
		})
	}
}

// A session takes orders' primary key index name after the probe, so the
// server names the new index orders_pkey1. The readback finds orders does not
// own the name it claimed and rolls back the whole set, type included.
func TestExecuteCreateSetRollsBackANameTakenAfterTheProbe(t *testing.T) {
	pool, schema := newPool(t)
	createAccounts(t, pool, schema)
	_, err := pool.Exec(t.Context(), fmt.Sprintf("CREATE TABLE %s.other (v int)", pgx.Identifier{schema}.Sanitize()))
	require.NoError(t, err)
	// Only orders' own statement names orders, so the occupant is created
	// once, while orders is created.
	set := createSetFor(t, pool, schema, orderSetFiles.types, orderSetFiles.tables[:1])
	testutil.RunDuringDDL(t, pool, testutil.DDLCommandStart, "CREATE TABLE", schema, "orders",
		fmt.Sprintf("CREATE INDEX orders_pkey ON %s.other (v)", schema))

	rep, err := executor.ExecuteCreateSet(t.Context(), pool, set, enumCreateBudget, enumCreateRetry)

	require.ErrorIs(t, err, executor.ErrCreateCollision)
	assert.ErrorContains(t, err, `"orders_pkey1" instead of "orders_pkey"`)
	assert.Empty(t, rep.Statements)
	assertNothingCreated(t, pool, schema)
	assert.False(t, relationExists(t, pool, schema, "orders_pkey1"))
}

// An event trigger fired by orders' CREATE TABLE hands the type, created one
// statement earlier, to another role. Every object is read back after the
// set's last statement, so the change is caught and nothing commits.
func TestExecuteCreateSetCatchesAnOwnerChangeALaterStatementMade(t *testing.T) {
	pool, schema := newPool(t)
	createAccounts(t, pool, schema)
	other := testutil.NewRole(t, pool, "NOLOGIN")
	set := createSetFor(t, pool, schema, orderSetFiles.types, orderSetFiles.tables)
	testutil.RunDuringDDL(t, pool, testutil.DDLCommandEnd, "CREATE TABLE", schema, "refunds",
		fmt.Sprintf("ALTER TYPE %s.order_status OWNER TO %s", pgx.Identifier{schema}.Sanitize(), pgx.Identifier{other}.Sanitize()))

	_, err := executor.ExecuteCreateSet(t.Context(), pool, set, enumCreateBudget, enumCreateRetry)

	require.ErrorIs(t, err, executor.ErrEnumTypeCreateMismatch)
	assert.ErrorContains(t, err, fmt.Sprintf("is owned by %q", other))
	var stepErr *executor.CreateSetStepError
	require.ErrorAs(t, err, &stepErr)
	assert.Equal(t, 1, stepErr.Step, "the failure names the type's statement")
	assertNothingCreated(t, pool, schema)
}

// The same event trigger hands orders itself to another role while refunds
// is created. The readback after the last statement refuses the set.
func TestExecuteCreateSetCatchesATableOwnerChangeALaterStatementMade(t *testing.T) {
	pool, schema := newPool(t)
	createAccounts(t, pool, schema)
	other := testutil.NewRole(t, pool, "NOLOGIN")
	set := createSetFor(t, pool, schema, orderSetFiles.types, orderSetFiles.tables)
	testutil.RunDuringDDL(t, pool, testutil.DDLCommandEnd, "CREATE TABLE", schema, "refunds",
		fmt.Sprintf("ALTER TABLE %s.orders OWNER TO %s", pgx.Identifier{schema}.Sanitize(), pgx.Identifier{other}.Sanitize()))

	_, err := executor.ExecuteCreateSet(t.Context(), pool, set, enumCreateBudget, enumCreateRetry)

	require.ErrorIs(t, err, executor.ErrInvariantViolation)
	assert.ErrorContains(t, err, "ST-9")
	assert.ErrorContains(t, err, fmt.Sprintf("would be owned by %s", other))
	assertNothingCreated(t, pool, schema)
}

// Each proof must match what it claims to prove before anything runs: the
// creation role, each type's absence proof and statement, and each table's
// absence proof and desired file.
func TestExecuteCreateSetRefusesProofsThatDoNotMatch(t *testing.T) {
	pool, schema := newPool(t)
	otherSchema := testutil.NewSchema(t, pool)
	valid := func(t *testing.T) executor.CreateSet {
		return createSetFor(t, pool, schema, []string{"CREATE TYPE order_status AS ENUM ('new')"},
			[]string{`CREATE TABLE orders (id bigint PRIMARY KEY, status order_status NOT NULL);`})
	}
	elsewhere := createSetFor(t, pool, otherSchema, []string{"CREATE TYPE order_status AS ENUM ('new')"},
		[]string{`CREATE TABLE orders (id bigint PRIMARY KEY);`})
	refunds, err := statement.ParseDesired(`CREATE TABLE refunds (id bigint PRIMARY KEY);`)
	require.NoError(t, err)

	cases := map[string]func(set *executor.CreateSet){
		"a zero creation role":             func(set *executor.CreateSet) { set.Role = preflight.CreationRole{} },
		"a type proof from another schema": func(set *executor.CreateSet) { set.Types[0].Absent = elsewhere.Types[0].Absent },
		"a zero type proof":                func(set *executor.CreateSet) { set.Types[0].Absent = preflight.AbsentType{} },
		"a type statement for another name": func(set *executor.CreateSet) {
			set.Types[0].Statement = mustParse(t, "CREATE TYPE shipment_status AS ENUM ('new')")
		},
		"a type statement that is not a type": func(set *executor.CreateSet) { set.Types[0].Statement = mustParse(t, "CREATE TABLE x (id int)") },
		"a table proof from another schema":   func(set *executor.CreateSet) { set.Tables[0].Absent = elsewhere.Tables[0].Absent },
		"a zero table proof":                  func(set *executor.CreateSet) { set.Tables[0].Absent = preflight.AbsentTarget{} },
		"a desired file for another table":    func(set *executor.CreateSet) { set.Tables[0].Desired = refunds },
	}
	for name, corrupt := range cases {
		t.Run(name, func(t *testing.T) {
			set := valid(t)
			corrupt(&set)
			_, err := executor.ExecuteCreateSet(t.Context(), pool, set, enumCreateBudget, enumCreateRetry)
			require.ErrorIs(t, err, executor.ErrInvariantViolation)
			_, _, exists := enumTypeState(t, pool, schema, "order_status")
			assert.False(t, exists)
			assert.False(t, relationExists(t, pool, schema, "orders"))
		})
	}
}

// A write transaction that stays open on the live table orders references
// outlasts the holder wait, so the set ends without requesting its lock and
// names the writer. No statement ran, so no lock budget was spent.
func TestExecuteCreateSetEndsWhenAWriterOnALiveTableOutlastsTheWait(t *testing.T) {
	pool, schema := newPool(t)
	createAccounts(t, pool, schema)
	set := createSetFor(t, pool, schema, orderSetFiles.types, orderSetFiles.tables)
	writerPID := openAccountsWriter(t, pool, schema)
	retry := executor.RetryPolicy{MaxAttempts: 3, InitialBackoff: 100 * time.Millisecond, MaxBackoff: time.Second, HolderWait: time.Second}

	_, err := executor.ExecuteCreateSet(t.Context(), pool, set, enumCreateBudget, retry)

	var holderErr *executor.LingeringHolderError
	require.ErrorAs(t, err, &holderErr)
	assert.Equal(t, uint32(writerPID), holderErr.PID)
	assert.Equal(t, schema+".accounts", holderErr.Table)
	assert.NotErrorAs(t, err, new(*executor.BudgetError))
	assertNothingCreated(t, pool, schema)
}

// The writer holds its lock past the lock budget of every attempt. Each
// attempt runs the whole set in a fresh transaction, times out at orders'
// CREATE TABLE and rolls back, so after the last attempt nothing exists and
// progress records the failure at that statement.
func TestExecuteCreateSetRetriesTheWholeSetOnALockTimeout(t *testing.T) {
	pool, schema := newPool(t)
	createAccounts(t, pool, schema)
	set := createSetFor(t, pool, schema, orderSetFiles.types, orderSetFiles.tables)
	openAccountsWriter(t, pool, schema)
	budget := executor.Budget{LockTimeout: 200 * time.Millisecond, StatementTimeout: 10 * time.Second}
	retry := executor.RetryPolicy{MaxAttempts: 2, InitialBackoff: 50 * time.Millisecond, MaxBackoff: 100 * time.Millisecond}
	tracker, err := progress.NewTracker(progress.WallClock{})
	require.NoError(t, err)

	_, err = executor.ExecuteCreateSetWithProgress(t.Context(), pool, set, budget, retry, tracker)

	var budgetErr *executor.BudgetError
	require.ErrorAs(t, err, &budgetErr)
	assert.Equal(t, executor.CauseLock, budgetErr.Cause)
	assert.Equal(t, 2, budgetErr.Attempts)
	snap, err := tracker.Progress(t.Context())
	require.NoError(t, err)
	assert.Equal(t, progress.PhaseFailed, snap.Phase)
	assert.Equal(t, 2, snap.Step, "each attempt failed at orders' CREATE TABLE")
	assertNothingCreated(t, pool, schema)
}

// Progress counts every statement of the set and finishes on the last one.
// A missing tracker is refused before anything runs.
func TestExecuteCreateSetWithProgressReportsEveryStatement(t *testing.T) {
	pool, schema := newPool(t)
	createAccounts(t, pool, schema)
	set := createSetFor(t, pool, schema, orderSetFiles.types, orderSetFiles.tables)

	_, err := executor.ExecuteCreateSetWithProgress(t.Context(), pool, set, enumCreateBudget, enumCreateRetry, nil)
	require.ErrorIs(t, err, executor.ErrInvariantViolation)
	assertNothingCreated(t, pool, schema)

	tracker, err := progress.NewTracker(progress.WallClock{})
	require.NoError(t, err)
	rep, err := executor.ExecuteCreateSetWithProgress(t.Context(), pool, set, enumCreateBudget, enumCreateRetry, tracker)
	require.NoError(t, err)
	snap, err := tracker.Progress(t.Context())
	require.NoError(t, err)
	assert.Equal(t, progress.PhaseFinished, snap.Phase)
	assert.Equal(t, 3, snap.TotalSteps)
	assert.Equal(t, 3, snap.Step)
	assert.Equal(t, rep.Statements[2], snap.Detail.Statement)
}

// The preview runs the set's transaction, readback included, and rolls it
// back. It lists exactly the statements a reviewed run then accepts and
// commits; a reviewed sequence that differs in order or content refuses the
// set before any DDL.
func TestPreviewAndReviewedCreateSet(t *testing.T) {
	pool, schema := newPool(t)
	createAccounts(t, pool, schema)
	set := createSetFor(t, pool, schema, orderSetFiles.types, orderSetFiles.tables)

	preview, err := executor.PreviewCreateSet(t.Context(), pool, set, enumCreateBudget, enumCreateRetry)
	require.NoError(t, err)
	require.Len(t, preview.Statements, 3)
	assertNothingCreated(t, pool, schema)

	// The plan read from the statements alone is the sequence the preview ran.
	var typeStatements []statement.Statement
	for _, typ := range set.Types {
		typeStatements = append(typeStatements, typ.Statement)
	}
	var desired []statement.DesiredSchema
	for _, table := range set.Tables {
		desired = append(desired, table.Desired)
	}
	plan, err := executor.PlanCreateSet(schema, typeStatements, desired)
	require.NoError(t, err)
	assert.Equal(t, preview.Statements, plan.Statements)
	assert.Equal(t, []string{"orders", "refunds"}, plan.Tables)

	reordered := slices.Clone(preview.Statements)
	reordered[1], reordered[2] = reordered[2], reordered[1]
	for name, reviewed := range map[string][]string{
		"reordered":   reordered,
		"missing one": preview.Statements[:2],
		"edited":      append(slices.Clone(preview.Statements[:2]), preview.Statements[2]+" "),
	} {
		t.Run(name, func(t *testing.T) {
			_, err := executor.ExecuteReviewedCreateSet(t.Context(), pool, set, reviewed, enumCreateBudget, enumCreateRetry)
			require.ErrorIs(t, err, executor.ErrCreateSetPlanChanged)
			assertNothingCreated(t, pool, schema)
		})
	}

	rep, err := executor.ExecuteReviewedCreateSet(t.Context(), pool, set, preview.Statements, enumCreateBudget, enumCreateRetry)
	require.NoError(t, err)
	assert.Equal(t, preview.Statements, rep.Statements)
	_, _, exists := enumTypeState(t, pool, schema, "order_status")
	assert.True(t, exists)
	assert.True(t, relationExists(t, pool, schema, "refunds"))
}
