package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/checkpoint"
	"github.com/block/pg-sprite/pkg/copier"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/migrate"
	"github.com/block/pg-sprite/pkg/plan"
	"github.com/block/pg-sprite/pkg/planner"
	"github.com/block/pg-sprite/pkg/router"
	"github.com/block/pg-sprite/pkg/schemachange"
	"github.com/block/pg-sprite/pkg/statement"
	"github.com/block/pg-sprite/pkg/verdict"
)

// The tests here stop a copy-and-swap run of
//
//	ALTER TABLE orders ALTER COLUMN qty TYPE bigint
//
// in verifying, with its shadow, its write fence, and its row standing, and
// then send another change on orders through the front doors a run takes
// apart from the imperative pipeline: the dry runs, which must end in the
// refusal the run would, and the desired file's row security change, which
// runs in a transaction of its own. They also discard the stopped run and
// send the refused change again, which then runs: the discard is the way
// out the refusal names.

// errStopped is what the checkpoint hook stops the copy-and-swap run with.
var errStopped = errors.New("stopped in verifying")

// stoppedOrders creates orders, with row security enabled and one policy so
// a row security file can describe it, and stops the retype of qty in
// verifying. It returns the database URL, the schema, and a pool on it.
// The database is the test's own: the dry runs' add-column probes create a
// temporary table without waiting for catalog locks, and on a database
// other packages share, autovacuum truncating a catalog their churn left
// bloated holds it ACCESS EXCLUSIVE and fails the probe. Catalogs are per
// database, so that churn cannot reach this one's.
func stoppedOrders(t *testing.T) (string, string, *pgxpool.Pool) {
	t.Helper()
	url, schema, pool, err := runOrdersRetype(t, func(_ context.Context, _ *pgxpool.Pool, _ string, cp checkpoint.Checkpoint) error {
		if cp.Phase == checkpoint.PhaseVerifying {
			return errStopped
		}
		return nil
	})
	require.ErrorIs(t, err, errStopped)
	return url, schema, pool
}

// runOrdersRetype creates orders as stoppedOrders describes and runs the
// offline retype of qty through copy-and-swap, calling stop after every
// save of its checkpoint row with the pool and the schema. It returns the
// database URL, the schema, a pool on it, and the run's error.
func runOrdersRetype(t *testing.T, stop func(context.Context, *pgxpool.Pool, string, checkpoint.Checkpoint) error) (string, string, *pgxpool.Pool, error) {
	t.Helper()
	url := testutil.NewDatabase(t, testutil.StartPostgres(t))
	cfg := dbconn.Config{URL: url, MaxConnsFloor: migrate.CopySwapMinConns(copier.Options{})}
	pool, err := dbconn.NewPool(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	schema := testutil.NewSchema(t, pool)
	_, err = pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %[1]s.orders (
			id   bigserial PRIMARY KEY,
			qty  integer NOT NULL,
			note text
		);
		ALTER TABLE %[1]s.orders ENABLE ROW LEVEL SECURITY;
		CREATE POLICY readers ON %[1]s.orders FOR SELECT USING (true);
		INSERT INTO %[1]s.orders (qty, note)
		SELECT g, 'note ' || g
		FROM generate_series(1, 500) g;`, schema))
	require.NoError(t, err)

	retype, err := statement.ParseOne(fmt.Sprintf(`
		ALTER TABLE %s.orders
			ALTER COLUMN qty TYPE bigint`, schema))
	require.NoError(t, err)
	opts := migrate.DefaultOptions()
	opts.CopySwap = migrate.CopySwapOptions{
		Enabled:       true,
		Connection:    cfg,
		FreeDiskBytes: testutil.UnlimitedDisk,
		BlockWrites:   schema + ".orders",
		OnCheckpoint: func(ctx context.Context, cp checkpoint.Checkpoint) error {
			return stop(ctx, pool, schema, cp)
		},
	}
	_, err = migrate.Run(t.Context(), pool, retype, opts)
	return url, schema, pool, err
}

// stoppedRunResult is the part of a verdict or a desired-state result the
// tests read.
type stoppedRunResult struct {
	Outcome verdict.Outcome `json:"outcome"`
	Reason  verdict.Reason  `json:"reason"`
	Cause   verdict.Cause   `json:"cause"`
	Detail  string          `json:"detail"`
}

// requireStoppedRunRefusal checks that out is the refusal of a change over
// the stopped run, with the refusal exit code.
func requireStoppedRunRefusal(t *testing.T, err error, out string) {
	t.Helper()
	require.ErrorIs(t, err, verdict.ErrRefused, out)
	var res stoppedRunResult
	require.NoError(t, json.Unmarshal([]byte(out), &res), out)
	assert.Equal(t, verdict.OutcomeRefused, res.Outcome, res.Detail)
	assert.Equal(t, verdict.ReasonCopyAndSwapRefused, res.Reason)
	assert.Equal(t, verdict.CauseCopyAndSwapRunStopped, res.Cause)
}

// The apply of
//
//	ALTER TABLE orders DROP COLUMN note
//
// is refused over the stopped retype, so its dry run is too, rather than
// print a plan the apply will not run. The dry run of the stopped retype
// itself is not refused over the stopped run: with --copy-and-swap and the
// stopped run's --block-writes its apply resumes the run, and the dry run's
// plan says so, the statement carrying the copy-and-swap route and backend
// and the phase it resumes from; without --copy-and-swap the apply refuses the closed
// route, and live, without --block-writes, it refuses to resume a run that
// blocked writes, and so does the dry run each time. Under --restart the
// dry run plans the run that starts over and discards nothing.
func TestMigrateDryRunRefusesAnotherStatementOverAStoppedCopySwapRun(t *testing.T) {
	url, schema, pool := stoppedOrders(t)

	drop := newMigrateCmd(url, fmt.Sprintf(`
		ALTER TABLE %s.orders
			DROP COLUMN note`, schema))
	drop.DryRun = true
	drop.JSON = true
	drop.AllowDestructive = schema + ".orders"
	var out strings.Builder
	requireStoppedRunRefusal(t, drop.run(t.Context(), &out), out.String())

	retypeSQL := fmt.Sprintf(`
		ALTER TABLE %s.orders
			ALTER COLUMN qty TYPE bigint`, schema)
	closed := newMigrateCmd(url, retypeSQL)
	closed.DryRun = true
	closed.JSON = true
	var refusal strings.Builder
	require.ErrorIs(t, closed.run(t.Context(), &refusal), verdict.ErrRefused, refusal.String())
	var res stoppedRunResult
	require.NoError(t, json.Unmarshal([]byte(refusal.String()), &res), refusal.String())
	assert.Equal(t, verdict.ReasonCopyAndSwapRefused, res.Reason)
	assert.Equal(t, verdict.CauseCopyAndSwapNotEnabled, res.Cause, "the resume needs the route opened, as the apply does")

	live := newMigrateCmd(url, retypeSQL)
	live.DryRun = true
	live.CopyAndSwap = true
	live.FreeDisk = byteSize(testutil.UnlimitedDisk)
	live.JSON = true
	var mismatch strings.Builder
	require.ErrorIs(t, live.run(t.Context(), &mismatch), verdict.ErrRefused, mismatch.String())
	require.NoError(t, json.Unmarshal([]byte(mismatch.String()), &res), mismatch.String())
	assert.Equal(t, verdict.ReasonCopyAndSwapRefused, res.Reason)
	assert.Equal(t, verdict.Cause(schemachange.CauseResumeModeMismatch), res.Cause,
		"a live resume of a run that blocked writes is refused, as the apply refuses it")

	var resumed *plan.Resume
	for _, restart := range []string{"", schema + ".orders"} {
		retype := newMigrateCmd(url, retypeSQL)
		retype.DryRun = true
		retype.CopyAndSwap = true
		retype.FreeDisk = byteSize(testutil.UnlimitedDisk)
		retype.BlockWrites = schema + ".orders"
		retype.Restart = restart
		retype.JSON = true
		var out strings.Builder
		require.NoError(t, retype.run(t.Context(), &out), "restart %q: %s", restart, out.String())
		var report plan.Report
		require.NoError(t, json.Unmarshal([]byte(out.String()), &report), out.String())
		assert.Equal(t, plan.FormatVersion, report.FormatVersion)
		assert.Equal(t, router.DispositionExecute, report.Disposition, out.String())
		require.Len(t, report.Statements, 1, out.String())
		ps := report.Statements[0]
		assert.Equal(t, planner.RouteCopyAndSwap, ps.Route, out.String())
		assert.Equal(t, router.BackendCopyAndSwap, ps.Backend, out.String())
		assert.Equal(t, router.DispositionExecute, ps.Disposition, out.String())
		assert.Empty(t, ps.ExecSQL, out.String())
		if restart == "" {
			require.NotNil(t, ps.Resumes, "the dry run plans the resume the apply makes: %s", out.String())
			assert.Equal(t, checkpoint.PhaseVerifying.String(), ps.Resumes.Phase)
			assert.Equal(t, plan.ResumeOffline, ps.Resumes.Mode, "the stopped run blocked writes")
			resumed = ps.Resumes
		} else {
			assert.Nil(t, ps.Resumes, "under --restart the run starts over, so the plan resumes nothing: %s", out.String())
		}
	}
	store, err := checkpoint.NewStore(pool, checkpoint.Options{})
	require.NoError(t, err)
	cp, err := store.Inspect(t.Context(), schema, "orders")
	require.NoError(t, err, "the dry run under --restart discarded nothing")
	assert.Equal(t, checkpoint.PhaseVerifying, cp.Phase)
	require.NotNil(t, resumed)
	assert.True(t, cp.UpdatedAt.Equal(resumed.LastSaved), "the resume names when the row was last saved: %v, row %v", resumed.LastSaved, cp.UpdatedAt)
}

// A retype whose copy-and-swap run stopped after its swap committed has put
// qty's new type live, so against the table's current shape the statement
// changes nothing a copy-and-swap would. The apply still hands it back to
// copy-and-swap to finish the run, and the dry run plans that: it exits 0
// with the statement on the copy-and-swap route, no literal SQL to run,
// and the resume from cutover. The run is stopped there by holding its
// checkpoint row locked from the cutover save, so the done save after the
// swap times out.
func TestMigrateDryRunPlansTheResumeOfARunWhoseSwapCommitted(t *testing.T) {
	var holder pgx.Tx
	url, schema, pool, err := runOrdersRetype(t, func(ctx context.Context, pool *pgxpool.Pool, schema string, cp checkpoint.Checkpoint) error {
		if cp.Phase != checkpoint.PhaseCutover {
			return nil
		}
		tx, err := pool.Begin(context.WithoutCancel(ctx))
		if err != nil {
			return err
		}
		holder = tx
		// Only this run's row: the checkpoint table is shared with every
		// other test on the server, whose saves would time out on it too.
		_, err = tx.Exec(ctx, `
			SELECT 1
			FROM pgsprite.pgsprite_checkpoint
			WHERE schema_name = $1
				AND table_name = 'orders'
			FOR UPDATE`, schema)
		return err
	})
	require.Error(t, err, "the done save timed out on the locked row")
	require.NotNil(t, holder)
	require.NoError(t, holder.Rollback(t.Context()))
	var qtyType string
	require.NoError(t, pool.QueryRow(t.Context(), `
		SELECT format_type(atttypid, atttypmod)
		FROM pg_attribute
		WHERE attrelid = format('%I.orders', $1::text)::regclass
			AND attname = 'qty'`, schema).Scan(&qtyType))
	require.Equal(t, "bigint", qtyType, "the swap committed: the table under the source's name has the new type")

	retype := newMigrateCmd(url, fmt.Sprintf(`
		ALTER TABLE %s.orders
			ALTER COLUMN qty TYPE bigint`, schema))
	retype.DryRun = true
	retype.CopyAndSwap = true
	retype.FreeDisk = byteSize(testutil.UnlimitedDisk)
	retype.BlockWrites = schema + ".orders"
	retype.JSON = true
	var out strings.Builder
	require.NoError(t, retype.run(t.Context(), &out), out.String())
	var report plan.Report
	require.NoError(t, json.Unmarshal([]byte(out.String()), &report), out.String())
	assert.Equal(t, router.DispositionExecute, report.Disposition, out.String())
	require.Len(t, report.Statements, 1, out.String())
	ps := report.Statements[0]
	assert.Equal(t, planner.RouteCopyAndSwap, ps.Route, out.String())
	assert.Equal(t, router.BackendCopyAndSwap, ps.Backend, out.String())
	assert.Empty(t, ps.ExecSQL, out.String())
	require.NotNil(t, ps.Resumes, out.String())
	assert.Equal(t, checkpoint.PhaseCutover.String(), ps.Resumes.Phase)
	assert.Equal(t, plan.ResumeOffline, ps.Resumes.Mode)
}

// A desired file that matches the source — which a run stopped before its
// swap has not changed — plans nothing, and the run refuses that empty plan
// over the stopped retype rather than report the table converged. Its dry
// run gives the same refusal.
func TestMigrateDesiredDryRunRefusesAnEmptyPlanOverAStoppedCopySwapRun(t *testing.T) {
	url, schema, _ := stoppedOrders(t)
	cmd := desiredCommand(t, url, schema, `
		CREATE TABLE orders (
			id   bigserial PRIMARY KEY,
			qty  integer NOT NULL,
			note text
		);`, "--dry-run")
	var out strings.Builder
	requireStoppedRunRefusal(t, cmd.run(t.Context(), &out), out.String())
}

// A desired file reverted to the source's shape, the retype of qty taken
// back out,
//
//	CREATE TABLE orders (
//		id   bigserial PRIMARY KEY,
//		qty  integer NOT NULL,
//		note text
//	);
//
// plans nothing for orders, and its run is refused over the stopped retype
// with copy-and-swap-run-stopped: reporting the table converged would leave
// the stopped run's row, shadow, and write fence standing. The refusal's
// remedy is the discard, which abandons the retype without running it; the
// same desired run then converges with nothing to run, and orders keeps
// its shape and rows with nothing of the stopped run left.
func TestMigrateDesiredRunsAnEmptyPlanOnceTheStoppedCopySwapRunIsDiscarded(t *testing.T) {
	url, schema, pool := stoppedOrders(t)
	const reverted = `
		CREATE TABLE orders (
			id   bigserial PRIMARY KEY,
			qty  integer NOT NULL,
			note text
		);`
	store, err := checkpoint.NewStore(pool, checkpoint.Options{})
	require.NoError(t, err)
	stopped, err := store.Inspect(t.Context(), schema, "orders")
	require.NoError(t, err)
	require.Equal(t, checkpoint.PhaseVerifying, stopped.Phase)
	require.Empty(t, stopped.SlotName, "the run blocked writes, so it holds no replication slot")
	shadow := schemachange.ShadowName(schema, "orders")

	var refusal strings.Builder
	err = desiredCommand(t, url, schema, reverted).run(t.Context(), &refusal)
	requireStoppedRunRefusal(t, err, refusal.String())
	var refused migrate.DesiredResult
	require.NoError(t, json.Unmarshal([]byte(refusal.String()), &refused), refusal.String())
	assert.Empty(t, refused.Plan.Statements, "the source still has the file's shape")
	assert.Empty(t, refused.Verdicts, "nothing was attempted")
	assert.Contains(t, refused.Detail, "pg-sprite discard "+schema+".orders", "the refusal names the way out")
	cp, err := store.Inspect(t.Context(), schema, "orders")
	require.NoError(t, err, "the refusal left the stopped run's row")
	assert.Equal(t, checkpoint.PhaseVerifying, cp.Phase)
	assert.True(t, relationInSchema(t, pool, schema, shadow), "the refusal left the stopped run's shadow")

	report, err := runDiscard(t, url, schema+".orders")
	require.NoError(t, err)
	assert.Equal(t, discardReport{
		FormatVersion: discardFormatVersion,
		Table:         schema + ".orders",
		Outcome:       discardOutcomeDiscarded,
		RowPhase:      "verifying",
		Shadow:        shadow,
		WriteFence:    true,
	}, report)

	var converged strings.Builder
	require.NoError(t, desiredCommand(t, url, schema, reverted).run(t.Context(), &converged), converged.String())
	var res migrate.DesiredResult
	require.NoError(t, json.Unmarshal([]byte(converged.String()), &res), converged.String())
	assert.Equal(t, verdict.OutcomeExecuted, res.Outcome, "%s: %s", res.Reason, res.Detail)
	assert.Empty(t, res.Cause)
	assert.Empty(t, res.Plan.Statements, "nothing to run: the table has the file's shape")
	assert.Empty(t, res.Verdicts)
	assert.Contains(t, res.Detail, "already converged", "nothing ran because the table already matches")

	_, err = store.Inspect(t.Context(), schema, "orders")
	require.ErrorIs(t, err, checkpoint.ErrNotFound, "the discard deleted the stopped run's row")
	assert.False(t, relationInSchema(t, pool, schema, shadow), "the shadow is dropped")
	assert.False(t, relationInSchema(t, pool, schema, schemachange.OldName(schema, "orders")), "no retained source: the swap never ran")
	assert.Equal(t, "integer", qtyTypeInSchema(t, pool, schema), "the stopped retype was discarded, not run")
	_, err = pool.Exec(t.Context(), fmt.Sprintf(`
		INSERT INTO %s.orders (qty, note)
		VALUES (501, 'note 501')`, schema))
	require.NoError(t, err, "the write fence is gone, so the source takes writes")
	var rows int
	require.NoError(t, pool.QueryRow(t.Context(), fmt.Sprintf(`
		SELECT count(*)
		FROM %s.orders`, schema)).Scan(&rows))
	assert.Equal(t, 501, rows, "every row of the source stands, and the write landed")
}

// relationInSchema reports whether schema has a relation of the name.
func relationInSchema(t *testing.T, pool *pgxpool.Pool, schema, name string) bool {
	t.Helper()
	var present bool
	require.NoError(t, pool.QueryRow(t.Context(), `
		SELECT EXISTS (
			SELECT 1
			FROM pg_catalog.pg_class c
			JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
			WHERE n.nspname = $1
			  AND c.relname = $2
		)`, schema, name).Scan(&present))
	return present
}

// qtyTypeInSchema is the type of schema's orders.qty: integer before the
// retype, bigint once its swap committed.
func qtyTypeInSchema(t *testing.T, pool *pgxpool.Pool, schema string) string {
	t.Helper()
	var typ string
	require.NoError(t, pool.QueryRow(t.Context(), `
		SELECT data_type
		FROM information_schema.columns
		WHERE table_schema = $1
		  AND table_name = 'orders'
		  AND column_name = 'qty'`, schema).Scan(&typ))
	return typ
}

// A desired file that reverts orders to
//
//	CREATE TABLE orders (
//	    id  int PRIMARY KEY,
//	    qty int NOT NULL
//	);
//
// while a live copy-and-swap retype of qty is stopped in catching_up is
// refused, as the offline run's is, but here the run holds a replication
// slot and a publication, which keep WAL pinned until someone discards. The
// discard drops both with the shadow and the row, and the same desired run
// then converges with nothing to run.
func TestMigrateDesiredRunsAnEmptyPlanOnceTheStoppedLiveCopySwapRunIsDiscarded(t *testing.T) {
	f := newDiscardFixture(t, testutil.StartPostgresWithSettings(t, "wal_level=logical", "wal_sender_timeout=2s"))
	stopped := f.stopRetypeAt(t, checkpoint.PhaseCatchingUp, false)
	require.NotEmpty(t, stopped.SlotName, "a live run names its slot")
	require.True(t, slotPresent(t, f.pool, stopped.SlotName))
	require.True(t, publicationPresent(t, f.pool, stopped.PublicationName))
	const reverted = `
		CREATE TABLE orders (
			id  int PRIMARY KEY,
			qty int NOT NULL
		);`

	var refusal strings.Builder
	err := desiredCommand(t, f.url, f.schema, reverted).run(t.Context(), &refusal)
	requireStoppedRunRefusal(t, err, refusal.String())
	assert.True(t, slotPresent(t, f.pool, stopped.SlotName), "the refusal left the stopped run's slot")
	assert.True(t, publicationPresent(t, f.pool, stopped.PublicationName), "the refusal left the stopped run's publication")
	assert.True(t, f.relationPresent(t, stopped.ShadowTable), "the refusal left the stopped run's shadow")
	_, found := f.row(t)
	assert.True(t, found, "the refusal left the stopped run's row")

	report, err := runDiscard(t, f.url, f.table())
	require.NoError(t, err)
	assert.Equal(t, discardReport{
		FormatVersion: discardFormatVersion,
		Table:         f.table(),
		Outcome:       discardOutcomeDiscarded,
		RowPhase:      "catching_up",
		Shadow:        stopped.ShadowTable,
		Slot:          stopped.SlotName,
		Publication:   stopped.PublicationName,
	}, report)
	// The discard itself removes all four, before any desired run.
	assert.False(t, slotPresent(t, f.pool, stopped.SlotName), "the discard dropped the slot")
	assert.False(t, publicationPresent(t, f.pool, stopped.PublicationName), "the discard dropped the publication")
	assert.False(t, f.relationPresent(t, stopped.ShadowTable), "the discard dropped the shadow")
	_, found = f.row(t)
	assert.False(t, found, "the discard deleted the row")

	var converged strings.Builder
	require.NoError(t, desiredCommand(t, f.url, f.schema, reverted).run(t.Context(), &converged), converged.String())
	var res migrate.DesiredResult
	require.NoError(t, json.Unmarshal([]byte(converged.String()), &res), converged.String())
	assert.Equal(t, verdict.OutcomeExecuted, res.Outcome, "%s: %s", res.Reason, res.Detail)
	assert.Empty(t, res.Plan.Statements, "nothing to run: the table has the file's shape")
	assert.Contains(t, res.Detail, "already converged", "nothing ran because the table already matches")

	assert.False(t, slotPresent(t, f.pool, stopped.SlotName), "the slot no longer holds WAL")
	assert.False(t, publicationPresent(t, f.pool, stopped.PublicationName))
	assert.False(t, f.relationPresent(t, stopped.ShadowTable))
	_, found = f.row(t)
	assert.False(t, found, "the checkpoint row is deleted")
	f.assertSourceUntouched(t, 1000)
}

// A desired file that adds a column plans
//
//	ALTER TABLE orders ADD COLUMN sku text
//
// whose run refuses it over the stopped retype when it reaches the
// statement. Its dry run gives the same refusal instead of the plan.
func TestMigrateDesiredDryRunRefusesAPlanOverAStoppedCopySwapRun(t *testing.T) {
	url, schema, _ := stoppedOrders(t)
	cmd := desiredCommand(t, url, schema, `
		CREATE TABLE orders (
			id   bigserial PRIMARY KEY,
			qty  integer NOT NULL,
			note text,
			sku  text
		);`, "--dry-run")
	var out strings.Builder
	requireStoppedRunRefusal(t, cmd.run(t.Context(), &out), out.String())
}

// rowSecurityChange is a desired file for orders whose table definition
// matches the source and whose row security adds a policy, a change the
// row security executor runs on the table in one transaction.
const rowSecurityChange = `
	CREATE TABLE orders (
		id   bigserial PRIMARY KEY,
		qty  integer NOT NULL,
		note text
	);
	ALTER TABLE orders ENABLE ROW LEVEL SECURITY;
	CREATE POLICY readers ON orders FOR SELECT USING (true);
	CREATE POLICY writers ON orders FOR INSERT WITH CHECK (true);`

// The row security change would add a policy to the source under the
// stopped run, whose cutover gate compares the source with the shape the
// run recorded, so it is refused before it locks the table, and the policy
// is not added.
func TestMigrateDesiredRowSecurityChangeIsRefusedOverAStoppedCopySwapRun(t *testing.T) {
	url, schema, pool := stoppedOrders(t)
	cmd := desiredCommand(t, url, schema, rowSecurityChange)
	var out strings.Builder
	requireStoppedRunRefusal(t, cmd.run(t.Context(), &out), out.String())

	var policies int
	require.NoError(t, pool.QueryRow(t.Context(), `
		SELECT count(*)
		FROM pg_catalog.pg_policies
		WHERE schemaname = $1
		  AND tablename = 'orders'`, schema).Scan(&policies))
	assert.Equal(t, 1, policies, "nothing was executed")
}

// The dry run of the same row security change gives the refusal the run
// would, in place of the review of the policy it adds.
func TestMigrateDesiredRowSecurityDryRunRefusesOverAStoppedCopySwapRun(t *testing.T) {
	url, schema, _ := stoppedOrders(t)
	cmd := desiredCommand(t, url, schema, rowSecurityChange, "--dry-run")
	var out strings.Builder
	requireStoppedRunRefusal(t, cmd.run(t.Context(), &out), out.String())
}
