package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	neturl "net/url"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/checkpoint"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/decode"
	"github.com/block/pg-sprite/pkg/migrate"
	"github.com/block/pg-sprite/pkg/schemachange"
	"github.com/block/pg-sprite/pkg/statement"
	"github.com/block/pg-sprite/pkg/verdict"
)

// The tests here stop a copy-and-swap run of
//
//	ALTER TABLE orders ALTER COLUMN qty TYPE bigint
//
// the way a kill or a Ctrl-C leaves it, and check that status and reap
// name what the stopped run holds and the discard that lets it go, and
// that running the statement again says it resumes the run. Each gets a
// database of its own: status lists every unfinished row and pg-sprite
// session in the connected database.

// newStoppedLiveRun creates orders on a server that decodes WAL and stops
// a live run of the retype at its first save in copying, with its shadow,
// its slot, and its row standing. Rows written to the source afterwards
// grow the WAL the slot retains, as the cluster's writes do in production.
func newStoppedLiveRun(t *testing.T) (discardFixture, checkpoint.Checkpoint) {
	t.Helper()
	server := testutil.StartPostgresWithSettings(t, "wal_level=logical", "wal_sender_timeout=2s")
	f := newDiscardFixture(t, testutil.NewDatabase(t, server))
	stopped := f.stopRetypeAt(t, checkpoint.PhaseCopying, false)
	require.NotEmpty(t, stopped.SlotName, "a live run names its slot")
	f.exec(t, `
		INSERT INTO %s.orders (id, qty)
		SELECT g, g * 10
		FROM generate_series(1001, 2000) g`)
	return f, stopped
}

// A live run stopped mid-copy is listed by status: its table, statement,
// phase, and last save, its inactive slot with the WAL it retains, no
// write fence, and the discard command. The text names the same and ends
// with both ways past the run. While a session holds the table's lock, as
// a run in progress does, the same row is listed as running, with that
// session's pid.
func TestStatusListsAStoppedLiveRunWithItsSlotAndTheDiscard(t *testing.T) {
	f, stopped := newStoppedLiveRun(t)

	report := runStatusJSON(t, f.url)

	assert.Equal(t, statusFormatVersion, report.FormatVersion)
	assert.Equal(t, checkpointTablePresent, report.CheckpointTable)
	require.Len(t, report.StoppedRuns, 1)
	run := report.StoppedRuns[0]
	assert.Equal(t, f.table(), run.Table)
	assert.Equal(t, stopped.Statement, run.Statement)
	assert.Equal(t, "copying", run.Phase)
	assert.True(t, stopped.UpdatedAt.Equal(run.UpdatedAt), "last saved %s, reported %s", stopped.UpdatedAt, run.UpdatedAt)
	assert.False(t, run.Running)
	assert.Zero(t, run.RunningPID)
	assert.False(t, run.WriteFence, "a live run fences nothing")
	assert.Equal(t, new(false), run.WriteFenceStanding, "a live run fences nothing")
	assert.Nil(t, run.WriteFenceStandingUnknown)
	require.NotNil(t, run.Slot)
	assert.Equal(t, stopped.SlotName, run.Slot.Name)
	assert.True(t, run.Slot.Exists)
	assert.False(t, run.Slot.Active, "nothing streams from a stopped run's slot")
	assert.Equal(t, string(decode.WALStatusReserved), run.Slot.WALStatus)
	require.NotNil(t, run.Slot.RetainedBytes)
	assert.Positive(t, *run.Slot.RetainedBytes, "the slot keeps the WAL written since it was made")

	cmd := &StatusCmd{DBFlags: DBFlags{URL: f.url}}
	var text strings.Builder
	require.NoError(t, cmd.run(t.Context(), &text))
	assert.Contains(t, text.String(), f.table()+": stopped in phase copying")
	assert.Contains(t, text.String(), "replication slot "+stopped.SlotName+": inactive, wal_status reserved, retaining ")
	assert.Contains(t, text.String(), "pg-sprite discard "+f.table()+"\n")

	holder, err := dbconn.AcquireTableLock(t.Context(), dbconn.Config{URL: f.url}, f.schema, "orders")
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, holder.Release(context.WithoutCancel(t.Context()))) })
	held := runStatusJSON(t, f.url)
	require.Len(t, held.StoppedRuns, 1)
	assert.True(t, held.StoppedRuns[0].Running)
	assert.Equal(t, holder.BackendPID(), held.StoppedRuns[0].RunningPID)
}

// reap --dry-run keeps the stopped run's slot as live and names the table
// whose run owns it, in the JSON and beside the slot in the text with the
// discard command that lets it go.
func TestReapDryRunNamesTheDiscardForAStoppedRunsSlot(t *testing.T) {
	f, stopped := newStoppedLiveRun(t)

	report := runReap(t, &ReapCmd{DBFlags: DBFlags{URL: f.url}, DryRun: true})

	assert.Equal(t, []string{stopped.SlotName}, report.Live)
	assert.Equal(t, []reapLiveRun{{Slot: stopped.SlotName, Table: f.table()}}, report.LiveRuns)
	assert.Empty(t, report.WouldDrop)

	var text strings.Builder
	require.NoError(t, (&ReapCmd{DBFlags: DBFlags{URL: f.url}, DryRun: true}).run(t.Context(), &text))
	assert.Contains(t, text.String(), "  "+stopped.SlotName+"  run on "+f.table()+
		"; pg-sprite status shows whether it is running, and a stopped run resumes with the same migrate command or lets the slot go with: pg-sprite discard "+f.table()+"\n")
}

// Running the stopped retype again resumes it, and the run says so on
// stderr without --debug, naming the table and the phase it resumes from.
// The record goes through the always-on operator logger, which a run
// without --debug still writes.
func TestMigrateResumeOfAStoppedRunSaysSoWithoutDebug(t *testing.T) {
	f, _ := newStoppedLiveRun(t)

	cmd := f.migrateCmd(false)
	cmd.JSON = true
	var diag syncWriter
	cmd.diagOut = &diag
	var out strings.Builder
	require.NoError(t, cmd.run(t.Context(), &out), out.String())

	assert.False(t, cmd.Debug)
	assert.Contains(t, diag.String(), `level=INFO msg="attempting to resume a stopped copy-and-swap run"`)
	assert.Contains(t, diag.String(), fmt.Sprintf("schema=%s table=orders phase=copying", f.schema))
	assert.Equal(t, "bigint", f.qtyType(t), "the resumed run finished the change")
}

// An offline run stopped while it verifies keeps no slot and leaves the
// source fenced, so status reports a null slot and the fence, and its
// resume step carries --block-writes, as the resume needs it.
func TestStatusShowsTheWriteFenceOfAStoppedOfflineRun(t *testing.T) {
	f := newDiscardFixture(t, testutil.NewDatabase(t, testutil.StartPostgres(t)))
	f.stopRetypeAt(t, checkpoint.PhaseVerifying, true)

	report := runStatusJSON(t, f.url)

	require.Len(t, report.StoppedRuns, 1)
	run := report.StoppedRuns[0]
	assert.Equal(t, "verifying", run.Phase)
	assert.Nil(t, run.Slot, "an offline run decodes no WAL")
	assert.True(t, run.WriteFence)
	assert.Equal(t, new(true), run.WriteFenceStanding, "the fence is enabled as the run installed it, so it refuses writes")

	cmd := &StatusCmd{DBFlags: DBFlags{URL: f.url}}
	var text strings.Builder
	require.NoError(t, cmd.run(t.Context(), &text))
	assert.Contains(t, text.String(), "write fence: installed")
	assert.Contains(t, text.String(), "--block-writes "+f.table()+" to resume, or abandon the change with: pg-sprite discard "+f.table()+"\n")
}

// A stopped offline run whose fence was disabled by hand still has the
// trigger on the table, which a discard takes off, so write_fence stays
// true; but the trigger no longer fires, so the table takes writes and
// write_fence_standing is false, as the migrate verdict's writes_blocked
// says for the same table. A table under the retained copy's name with a
// fence that stands does not count either: before the cutover no swap has
// carried the run's fence there. Its resume still carries --block-writes:
// the disabled trigger is still the run's fence.
func TestStatusShowsAWriteFenceDisabledByHandAsNotStanding(t *testing.T) {
	f := newDiscardFixture(t, testutil.NewDatabase(t, testutil.StartPostgres(t)))
	f.stopRetypeAt(t, checkpoint.PhaseVerifying, true)
	f.exec(t, `ALTER TABLE %s.orders DISABLE TRIGGER pgsprite_write_fence`)
	f.exec(t, `INSERT INTO %s.orders (id, qty) VALUES (5001, 1)`)
	old := pgx.Identifier{f.schema, schemachange.OldName(f.schema, "orders")}.Sanitize()
	_, err := f.pool.Exec(t.Context(), `CREATE TABLE `+old+` (id int PRIMARY KEY)`)
	require.NoError(t, err)
	_, err = f.pool.Exec(t.Context(), `
		CREATE TRIGGER pgsprite_write_fence
			BEFORE INSERT OR UPDATE OR DELETE OR TRUNCATE ON `+old+`
			FOR EACH STATEMENT
			EXECUTE FUNCTION pgsprite.pgsprite_write_fence()`)
	require.NoError(t, err)
	_, err = f.pool.Exec(t.Context(), `ALTER TABLE `+old+` ENABLE ALWAYS TRIGGER pgsprite_write_fence`)
	require.NoError(t, err)

	report := runStatusJSON(t, f.url)

	require.Len(t, report.StoppedRuns, 1)
	run := report.StoppedRuns[0]
	assert.Equal(t, "verifying", run.Phase)
	assert.True(t, run.WriteFence, "the disabled trigger is still on the table")
	assert.Equal(t, new(false), run.WriteFenceStanding, "a disabled fence refuses no write, and a verifying row's retained copy is not read")

	cmd := &StatusCmd{DBFlags: DBFlags{URL: f.url}}
	var text strings.Builder
	require.NoError(t, cmd.run(t.Context(), &text))
	assert.Contains(t, text.String(), "--block-writes "+f.table()+" to resume")
}

// A stopped offline run whose fence trigger was dropped by hand leaves no
// fence on the table, but its row still names neither a slot nor a
// publication, and migrate reads the run's mode from the row: the same
// statement without --block-writes is refused as resume-mode-mismatch. So
// status reads the mode from the row too, and its resume step carries
// --block-writes with no fence to show, saying the resume refuses the
// table's writes again. The command it names resumes the run and finishes
// it.
func TestStatusResumesAnOfflineRunWhoseFenceWasDroppedWithBlockWrites(t *testing.T) {
	f := newDiscardFixture(t, testutil.NewDatabase(t, testutil.StartPostgres(t)))
	stopped := f.stopRetypeAt(t, checkpoint.PhaseVerifying, true)
	require.Empty(t, stopped.SlotName, "an offline run names no slot")
	require.Empty(t, stopped.PublicationName, "an offline run names no publication")
	f.exec(t, `DROP TRIGGER pgsprite_write_fence ON %s.orders`)

	report := runStatusJSON(t, f.url)

	require.Len(t, report.StoppedRuns, 1)
	run := report.StoppedRuns[0]
	assert.Equal(t, "verifying", run.Phase)
	assert.Nil(t, run.Slot, "an offline run decodes no WAL")
	assert.False(t, run.WriteFence, "the fence trigger was dropped")
	assert.Equal(t, new(false), run.WriteFenceStanding, "no fence is left to refuse writes")

	cmd := &StatusCmd{DBFlags: DBFlags{URL: f.url}}
	var text strings.Builder
	require.NoError(t, cmd.run(t.Context(), &text))
	assert.Contains(t, text.String(), "    next: re-run the same pg-sprite migrate --copy-and-swap command with --block-writes "+f.table()+
		" to resume (the resume installs the write fence again, refusing every write to "+f.table()+
		" until it finishes), or abandon the change with: pg-sprite discard "+f.table()+"\n")

	live := f.migrateCmd(false)
	live.DryRun = true
	live.JSON = true
	var out strings.Builder
	require.ErrorIs(t, live.run(t.Context(), &out), verdict.ErrRefused, out.String())
	var res stoppedRunResult
	require.NoError(t, json.Unmarshal([]byte(out.String()), &res), out.String())
	assert.Equal(t, verdict.Cause(schemachange.CauseResumeModeMismatch), res.Cause,
		"migrate refuses to resume the run without --block-writes, fence or no fence")

	resume := f.migrateCmd(true)
	var resumed strings.Builder
	require.NoError(t, resume.run(t.Context(), &resumed), "the resume status names finishes the run: %s", resumed.String())
	assert.Empty(t, runStatusJSON(t, f.url).StoppedRuns, "no row is left once the resume finished")
}

// A stopped live run's row names its slot and publication, and migrate
// resumes it only without --block-writes. A trigger of the write fence's
// name on its table, which the run did not install, is reported as a
// fence trigger that refuses no write, and the resume step still leaves
// --block-writes out.
func TestStatusResumesALiveRunWithoutBlockWritesWhateverTriggerItsTableCarries(t *testing.T) {
	f, stopped := newStoppedLiveRun(t)
	require.NotEmpty(t, stopped.PublicationName, "a live run names its publication")
	schema := pgx.Identifier{f.schema}.Sanitize()
	_, err := f.pool.Exec(t.Context(), `
		CREATE FUNCTION `+schema+`.audit_orders()
		RETURNS trigger
		LANGUAGE plpgsql
		AS $$ BEGIN RETURN NULL; END $$`)
	require.NoError(t, err)
	_, err = f.pool.Exec(t.Context(), `
		CREATE TRIGGER pgsprite_write_fence
			BEFORE INSERT OR UPDATE OR DELETE ON `+schema+`.orders
			FOR EACH STATEMENT
			EXECUTE FUNCTION `+schema+`.audit_orders()`)
	require.NoError(t, err)

	report := runStatusJSON(t, f.url)

	require.Len(t, report.StoppedRuns, 1)
	run := report.StoppedRuns[0]
	assert.Equal(t, "copying", run.Phase)
	require.NotNil(t, run.Slot)
	assert.Equal(t, stopped.SlotName, run.Slot.Name)
	assert.True(t, run.WriteFence, "a trigger of the fence's name is on the table")
	assert.Equal(t, new(false), run.WriteFenceStanding, "the trigger is not of the fence's shape, so it refuses no write")

	cmd := &StatusCmd{DBFlags: DBFlags{URL: f.url}}
	var text strings.Builder
	require.NoError(t, cmd.run(t.Context(), &text))
	assert.Contains(t, text.String(), "    next: re-run the same pg-sprite migrate --copy-and-swap command"+
		" to resume, or abandon the change with: pg-sprite discard "+f.table()+"\n")
}

// An offline run's swap renames the fenced source to its _old name, so the
// fence rides along to the retained copy, and the run then drops that copy
// or, under --keep-old, takes the fence off it. A run killed between the
// swap and that step leaves a cutover row and a retained source that still
// carries its fence. The test reaches that state by stopping a --keep-old
// run after its swap, whose done save times out on the row a second
// session holds locked, and putting the fence the settle took off back on
// the retained copy as the install shapes it. The table under the source's
// name, the new one, carries no fence trigger, so write_fence is false;
// the cutover row's fence is read on the retained copy too, as migrate
// reads it, so write_fence_standing is true and the resume carries
// --block-writes.
func TestStatusFollowsTheRetainedSourceForACutoverRowsWriteFence(t *testing.T) {
	f := newDiscardFixture(t, testutil.NewDatabase(t, testutil.StartPostgres(t)))
	cmd := f.migrateCmd(true)
	cmd.KeepOld = true
	opts := cmd.options(slog.New(slog.DiscardHandler))
	var holder pgx.Tx
	opts.CopySwap.OnCheckpoint = func(ctx context.Context, cp checkpoint.Checkpoint) error {
		if cp.Phase != checkpoint.PhaseCutover {
			return nil
		}
		tx, err := f.pool.Begin(context.WithoutCancel(ctx))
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
			FOR UPDATE`, f.schema)
		return err
	}
	// The run's pool is the one the migrate command builds, sized for the
	// copy-and-swap route; a default pool on a small runner is refused.
	pool, err := dbconn.NewPool(t.Context(), cmd.Config())
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	st, err := statement.ParseOne(cmd.Alter)
	require.NoError(t, err)
	_, err = migrate.Run(t.Context(), pool, st, opts)
	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr, "the done save timed out on the locked row")
	require.Equal(t, "55P03", pgErr.Code, "the done save timed out on the locked row: lock_not_available")
	require.NotNil(t, holder)
	require.NoError(t, holder.Rollback(t.Context()))
	require.Equal(t, "bigint", f.qtyType(t), "the swap committed: the table under the source's name has the new type")
	old := pgx.Identifier{f.schema, schemachange.OldName(f.schema, "orders")}.Sanitize()
	_, err = f.pool.Exec(t.Context(), `
		CREATE TRIGGER pgsprite_write_fence
			BEFORE INSERT OR UPDATE OR DELETE OR TRUNCATE ON `+old+`
			FOR EACH STATEMENT
			EXECUTE FUNCTION pgsprite.pgsprite_write_fence()`)
	require.NoError(t, err)
	_, err = f.pool.Exec(t.Context(), `ALTER TABLE `+old+` ENABLE ALWAYS TRIGGER pgsprite_write_fence`)
	require.NoError(t, err)

	report := runStatusJSON(t, f.url)

	require.Len(t, report.StoppedRuns, 1)
	run := report.StoppedRuns[0]
	assert.Equal(t, "cutover", run.Phase)
	assert.False(t, run.WriteFence, "the swapped-in table carries no fence")
	assert.Equal(t, new(true), run.WriteFenceStanding, "the retained source carries the fence, enabled")

	status := &StatusCmd{DBFlags: DBFlags{URL: f.url}}
	var text strings.Builder
	require.NoError(t, status.run(t.Context(), &text))
	assert.Contains(t, text.String(), "--block-writes "+f.table()+" to resume")
}

// Whether a run's write fence refuses writes is read by resolving its table
// by name, which needs USAGE on the table's schema. A role that may read
// the checkpoint table but not enter one run's schema still gets the whole
// report: the sessions, every other run, and that run listed with the
// trigger it carries, read from the catalogs, and write_fence_standing null
// with write_fence_standing_unknown saying why, never false. A live run in
// another schema the role may not enter carries no fence trigger, which
// the catalogs show, so its fence is known not to refuse writes and is
// reported false without a read by name. The run in the schema the role
// may enter is held by a session, as a run in progress holds it, so the
// report lists a session too.
func TestStatusReportsTheFenceOfARunInASchemaTheRoleMayNotEnterAsUnknown(t *testing.T) {
	url := testutil.NewDatabase(t, testutil.StartPostgresWithSettings(t, "wal_level=logical", "wal_sender_timeout=2s"))
	readable := newDiscardFixture(t, url)
	hidden := newDiscardFixture(t, url)
	readable.stopRetypeAt(t, checkpoint.PhaseVerifying, true)
	hidden.stopRetypeAt(t, checkpoint.PhaseVerifying, true)
	hiddenLive := newDiscardFixture(t, url)
	hiddenLive.stopRetypeAt(t, checkpoint.PhaseCatchingUp, false)

	// Roles are cluster-global, so a unique name plus a cleanup drop keeps
	// a shared server reusable. The role may read the checkpoint table and
	// enter the readable run's schema, and nothing in the hidden run's.
	role := fmt.Sprintf("status_fence_reader_%d", os.Getpid())
	quoted := pgx.Identifier{role}.Sanitize()
	_, err := readable.pool.Exec(t.Context(), "CREATE ROLE "+quoted+" LOGIN PASSWORD 'status-test-only'")
	require.NoError(t, err)
	t.Cleanup(func() {
		ctx := context.WithoutCancel(t.Context())
		_, err := readable.pool.Exec(ctx, "DROP OWNED BY "+quoted)
		assert.NoError(t, err)
		_, err = readable.pool.Exec(ctx, "DROP ROLE IF EXISTS "+quoted)
		assert.NoError(t, err)
	})
	_, err = readable.pool.Exec(t.Context(), "GRANT USAGE ON SCHEMA pgsprite TO "+quoted)
	require.NoError(t, err)
	_, err = readable.pool.Exec(t.Context(), "GRANT SELECT ON pgsprite.pgsprite_checkpoint TO "+quoted)
	require.NoError(t, err)
	readable.exec(t, "GRANT USAGE ON SCHEMA %s TO "+quoted)
	u, err := neturl.Parse(url)
	require.NoError(t, err)
	u.User = neturl.UserPassword(role, "status-test-only")

	holder, err := dbconn.AcquireTableLock(t.Context(), dbconn.Config{URL: url}, readable.schema, "orders")
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, holder.Release(context.WithoutCancel(t.Context()))) })

	report := runStatusJSON(t, u.String())

	assert.Equal(t, checkpointTablePresent, report.CheckpointTable)
	assert.Contains(t, sessionPIDs(report.Sessions), int(holder.BackendPID()), "the session holding the readable run's table is listed")
	runs := map[string]statusRun{}
	for _, run := range report.StoppedRuns {
		runs[run.Table] = run
	}
	require.Contains(t, runs, readable.table())
	require.Contains(t, runs, hidden.table())
	require.Contains(t, runs, hiddenLive.table())

	seen := runs[readable.table()]
	assert.True(t, seen.Running)
	assert.Equal(t, holder.BackendPID(), seen.RunningPID)
	assert.True(t, seen.WriteFence)
	assert.Equal(t, new(true), seen.WriteFenceStanding, "the role may enter this schema, so the fence is read")
	assert.Nil(t, seen.WriteFenceStandingUnknown)

	unseen := runs[hidden.table()]
	assert.False(t, unseen.Running)
	assert.Equal(t, "verifying", unseen.Phase)
	assert.True(t, unseen.WriteFence, "the trigger is read from the catalogs, which need no schema privilege")
	assert.Nil(t, unseen.WriteFenceStanding, "whether the fence refuses writes is unknown, not false")
	require.NotNil(t, unseen.WriteFenceStandingUnknown)
	assert.Equal(t, writeFenceUnknownPermissionDenied, *unseen.WriteFenceStandingUnknown)

	live := runs[hiddenLive.table()]
	assert.False(t, live.WriteFence, "a live run installs no fence trigger")
	assert.Equal(t, new(false), live.WriteFenceStanding, "no trigger and no swap: known not to refuse writes, though the role may not enter the schema")
	assert.Nil(t, live.WriteFenceStandingUnknown)

	// The JSON carries the unknown as an explicit null beside its reason,
	// not as a missing field.
	cmd := &StatusCmd{DBFlags: DBFlags{URL: u.String()}, JSON: true}
	var out strings.Builder
	require.NoError(t, cmd.run(t.Context(), &out))
	var raw struct {
		StoppedRuns []map[string]json.RawMessage `json:"stopped_runs"`
	}
	require.NoError(t, json.Unmarshal([]byte(out.String()), &raw), out.String())
	var hiddenRaw map[string]json.RawMessage
	for _, run := range raw.StoppedRuns {
		if string(run["table"]) == strconv.Quote(hidden.table()) {
			hiddenRaw = run
		}
	}
	require.NotNil(t, hiddenRaw, out.String())
	assert.Equal(t, "null", string(hiddenRaw["write_fence_standing"]))
	assert.Equal(t, `"permission-denied"`, string(hiddenRaw["write_fence_standing_unknown"]))

	// The text report is written too, with no error.
	text := &StatusCmd{DBFlags: DBFlags{URL: u.String()}}
	require.NoError(t, text.run(t.Context(), io.Discard))
}

// sessionPIDs lists the backend pids of the report's sessions.
func sessionPIDs(sessions []session) []int {
	pids := make([]int, 0, len(sessions))
	for _, s := range sessions {
		pids = append(pids, s.PID)
	}
	return pids
}

// A role that may not read the checkpoint table cannot know whether a run
// is stopped, so status says the runs are unknown rather than that there
// are none, and still lists the sessions.
func TestStatusReportsACheckpointTableTheRoleMayNotRead(t *testing.T) {
	url := testutil.NewDatabase(t, testutil.StartPostgres(t))
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	store, err := checkpoint.NewStore(pool, checkpoint.Options{})
	require.NoError(t, err)
	require.NoError(t, store.Ensure(t.Context()))

	// Roles are cluster-global, so a unique name plus a cleanup drop keeps
	// a shared server reusable.
	role := fmt.Sprintf("status_reader_%d", os.Getpid())
	_, err = pool.Exec(t.Context(), "CREATE ROLE "+pgx.Identifier{role}.Sanitize()+" LOGIN PASSWORD 'status-test-only'")
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := pool.Exec(context.WithoutCancel(t.Context()), "DROP ROLE IF EXISTS "+pgx.Identifier{role}.Sanitize())
		assert.NoError(t, err)
	})
	u, err := neturl.Parse(url)
	require.NoError(t, err)
	u.User = neturl.UserPassword(role, "status-test-only")

	report := runStatusJSON(t, u.String())

	assert.Equal(t, checkpointTablePermissionDenied, report.CheckpointTable)
	assert.Equal(t, []statusRun{}, report.StoppedRuns)
	cmd := &StatusCmd{DBFlags: DBFlags{URL: u.String()}}
	var text strings.Builder
	require.NoError(t, cmd.run(t.Context(), &text))
	assert.Contains(t, text.String(), "copy-and-swap runs: unknown: this role may not read pgsprite.pgsprite_checkpoint")
}
