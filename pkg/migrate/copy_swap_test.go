package migrate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/checkpoint"
	"github.com/block/pg-sprite/pkg/checksum"
	"github.com/block/pg-sprite/pkg/copier"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/decode"
	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/schemachange"
	"github.com/block/pg-sprite/pkg/statement"
	"github.com/block/pg-sprite/pkg/suggest"
	"github.com/block/pg-sprite/pkg/verdict"
)

func parseCopySwapStatement(t *testing.T) statement.Statement {
	t.Helper()
	st, err := statement.ParseOne("ALTER TABLE billing.orders ALTER COLUMN id TYPE bigint")
	require.NoError(t, err)
	return st
}

// The route is in preview and closed until the policy opens it: a
// statement that routes to copy-and-swap under the zero CopySwapOptions is
// refused as a capability boundary, with its own cause, before the route's
// connection is even looked at — the connection here is unset and the pool
// nil, and neither is reached. The refusal is a verdict, not an error: the
// caller wired nothing wrong, the route is simply not open to it.
func TestCopyAndSwapIsClosedUntilEnabled(t *testing.T) {
	st := parseCopySwapStatement(t)
	v, err := copyAndSwap(t.Context(), nil, st, Options{}, 1, slog.New(slog.DiscardHandler))
	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeRefused, v.Outcome)
	assert.Equal(t, verdict.ReasonCopyAndSwapRefused, v.Reason)
	assert.Equal(t, verdict.CauseCopyAndSwapNotEnabled, v.Cause)
	assert.Equal(t, verdict.ClassCapabilityBoundary, v.Class)
	assert.Equal(t, "billing.orders", v.Table)
	assert.Equal(t, st.SQL(), v.Statement)
	assert.Empty(t, v.Code, "a refusal is not a failure")
	assert.Contains(t, v.Detail, "nothing was executed")
}

// The route cannot open its dedicated sessions from a pool alone, so a
// caller that opens the route for a statement without naming the
// connection stops before any database work, with the zero verdict that
// means "nothing was executed".
func TestCopyAndSwapRequiresTheConnection(t *testing.T) {
	opts := Options{CopySwap: CopySwapOptions{Enabled: true}}
	v, err := copyAndSwap(t.Context(), nil, parseCopySwapStatement(t), opts, 1, slog.New(slog.DiscardHandler))
	require.ErrorIs(t, err, ErrCopySwapConnectionRequired)
	assert.Zero(t, v)
}

// A preflight refusal is a refused verdict under the one reason, carrying
// the preflight's own cause and the class the registry gives it; a missing
// privilege is the same insufficient-privileges refusal the native path
// produces; anything else stopped the pipeline before a verdict.
func TestCopySwapPreflightVerdict(t *testing.T) {
	st := parseCopySwapStatement(t)

	t.Run("a refused shape is a capability boundary with its cause", func(t *testing.T) {
		shapeErr := &preflight.UnsupportedCopySwapShapeError{Cause: preflight.CopySwapCauseUnlogged, Detail: "the table is UNLOGGED"}
		v, err := copySwapPreflightVerdict(st, fmt.Errorf("preflight: %w", shapeErr))
		require.NoError(t, err)
		assert.Equal(t, verdict.OutcomeRefused, v.Outcome)
		assert.Equal(t, verdict.ReasonCopyAndSwapRefused, v.Reason)
		assert.Equal(t, verdict.ClassCapabilityBoundary, v.Class)
		assert.Equal(t, verdict.Cause(preflight.CopySwapCauseUnlogged), v.Cause)
		assert.Equal(t, "billing.orders", v.Table)
		assert.Contains(t, v.Detail, "UNLOGGED")
	})

	t.Run("a refused shape lists every cause under its own class", func(t *testing.T) {
		// The verdict's cause and class stay the first cause's; the list
		// carries each cause's own class, so an environmental cause behind
		// a capability boundary is not hidden.
		shapeErr := &preflight.UnsupportedCopySwapShapeError{
			Cause:  preflight.CopySwapCauseForceRLS,
			Detail: "the table has FORCE ROW LEVEL SECURITY",
			Causes: []preflight.CopySwapShapeCause{
				{Cause: preflight.CopySwapCauseForceRLS, Detail: "the table has FORCE ROW LEVEL SECURITY", NextStep: "make this change another way"},
				{Cause: preflight.CopySwapCauseReplicaIdentity, Detail: "replica identity is NOTHING", NextStep: "set REPLICA IDENTITY DEFAULT"},
			},
		}
		v, err := copySwapPreflightVerdict(st, shapeErr)
		require.NoError(t, err)
		assert.Equal(t, verdict.ClassCapabilityBoundary, v.Class)
		assert.Equal(t, verdict.Cause(preflight.CopySwapCauseForceRLS), v.Cause)
		assert.Equal(t, []verdict.RefusalCause{
			{Cause: verdict.Cause(preflight.CopySwapCauseForceRLS), Class: verdict.ClassCapabilityBoundary,
				Detail: "the table has FORCE ROW LEVEL SECURITY", NextStep: "make this change another way"},
			{Cause: verdict.Cause(preflight.CopySwapCauseReplicaIdentity), Class: verdict.ClassEnvironmental,
				Detail: "replica identity is NOTHING", NextStep: "set REPLICA IDENTITY DEFAULT"},
		}, v.Causes)
	})

	t.Run("a shape cause outside the closed set fails closed", func(t *testing.T) {
		shapeErr := &preflight.UnsupportedCopySwapShapeError{
			Cause:  preflight.CopySwapCauseUnlogged,
			Detail: "the table is UNLOGGED",
			Causes: []preflight.CopySwapShapeCause{
				{Cause: preflight.CopySwapCauseUnlogged},
				{Cause: "not-a-cause"},
			},
		}
		_, err := copySwapPreflightVerdict(st, shapeErr)
		require.ErrorIs(t, err, executor.ErrInvariantViolation)
	})

	t.Run("a refused environment lists no shape causes", func(t *testing.T) {
		v, err := copySwapPreflightVerdict(st, &preflight.CopySwapEnvironmentError{Cause: preflight.CopySwapCauseDiskHeadroom})
		require.NoError(t, err)
		assert.Empty(t, v.Causes)
	})

	t.Run("a keyless table carries the guidance to add an integer key", func(t *testing.T) {
		shapeErr := &preflight.UnsupportedCopySwapShapeError{
			Cause:        preflight.CopySwapCausePKUnsupported,
			Detail:       "the primary key has 0 columns; exactly one is required",
			NoPrimaryKey: true,
		}
		v, err := copySwapPreflightVerdict(st, fmt.Errorf("preflight: %w", shapeErr))
		require.NoError(t, err)
		assert.Equal(t, verdict.Cause(preflight.CopySwapCausePKUnsupported), v.Cause)
		assert.Equal(t, suggest.GuidanceAddIntegerPrimaryKey, v.Guidance)
		assert.Contains(t, v.Detail, "docs/primary-keys.md#add-a-primary-key-online")
	})

	t.Run("a uuid-keyed table carries no guidance", func(t *testing.T) {
		// A table has one primary key, and no online route replaces it,
		// so there is no add-a-key step to point at.
		shapeErr := &preflight.UnsupportedCopySwapShapeError{
			Cause:  preflight.CopySwapCausePKUnsupported,
			Detail: "primary-key column id has type uuid; smallint, integer, or bigint is required",
		}
		v, err := copySwapPreflightVerdict(st, shapeErr)
		require.NoError(t, err)
		assert.Equal(t, verdict.Cause(preflight.CopySwapCausePKUnsupported), v.Cause)
		assert.Empty(t, v.Guidance)
		assert.Equal(t, shapeErr.Error(), v.Detail)
	})

	t.Run("a refused environment is environmental with its cause", func(t *testing.T) {
		envErr := &preflight.CopySwapEnvironmentError{Cause: preflight.CopySwapCauseDiskHeadroom, Detail: "0 bytes free"}
		v, err := copySwapPreflightVerdict(st, envErr)
		require.NoError(t, err)
		assert.Equal(t, verdict.OutcomeRefused, v.Outcome)
		assert.Equal(t, verdict.ClassEnvironmental, v.Class)
		assert.Equal(t, verdict.Cause(preflight.CopySwapCauseDiskHeadroom), v.Cause)
	})

	t.Run("a missing privilege is the native path's privilege refusal", func(t *testing.T) {
		privErr := &preflight.PrivilegeError{Tier: preflight.TierCopyAndSwap, Check: "rolreplication", Grant: `ALTER ROLE "app" REPLICATION`}
		v, err := copySwapPreflightVerdict(st, privErr)
		require.NoError(t, err)
		assert.Equal(t, verdict.OutcomeRefused, v.Outcome)
		assert.Equal(t, verdict.ReasonInsufficientPrivileges, v.Reason)
		assert.Contains(t, v.Detail, privErr.Grant)
	})

	t.Run("any other error stops before a verdict", func(t *testing.T) {
		v, err := copySwapPreflightVerdict(st, errors.New("connection reset"))
		require.Error(t, err)
		assert.Zero(t, v)
	})
}

// An error out of the Runner is either a shadow refusal — a refused verdict
// carrying the shadow's cause under the class the cause declares — or a
// failure returned with its error, coded so automation can tell a stopped
// run from a cancelled one from a breach of the engine's own contract.
func TestCopySwapRunVerdict(t *testing.T) {
	st := parseCopySwapStatement(t)

	t.Run("a shadow refusal is refused with its cause under the class it declares", func(t *testing.T) {
		refusal := &schemachange.RefusalError{Cause: schemachange.CauseNameTaken, Detail: "a relation wears the shadow's name"}
		v, err := copySwapRunVerdict(st, holdSlot, fmt.Errorf("run billing.orders: %w", refusal))
		require.NoError(t, err)
		assert.Equal(t, verdict.OutcomeRefused, v.Outcome)
		assert.Equal(t, verdict.ReasonCopyAndSwapRefused, v.Reason)
		assert.Equal(t, verdict.ClassEnvironmental, v.Class)
		assert.Equal(t, verdict.Cause(schemachange.CauseNameTaken), v.Cause)
		assert.Empty(t, v.Code, "a refusal is not a failure")
	})

	t.Run("a divergence is a failure whose remedy is to start the run over", func(t *testing.T) {
		divergence := &checksum.DivergenceError{Report: checksum.Report{Chunks: 3, Mismatches: []checksum.Mismatch{{}}}}
		runErr := fmt.Errorf("run billing.orders: %w", divergence)
		v, err := copySwapRunVerdict(st, holdSlot, runErr)
		assert.ErrorIs(t, err, runErr)
		assert.Equal(t, verdict.OutcomeFailed, v.Outcome)
		assert.Equal(t, string(executor.CodeExecutionFailed), v.Code)
		assert.Equal(t, "billing.orders", v.Table)
		assert.Contains(t, v.Detail, "start the run over")
		assert.Contains(t, v.Detail, "drops the replication slot", "a live run's hold is its slot")
		assert.NotContains(t, v.Detail, "resumes")
		assert.False(t, v.WritesBlocked, "a live run never took the table offline for writes")
		assert.False(t, v.Abandoned, "a divergence leaves the run standing for --restart")
	})

	// The divergence's two ways out name the resolved table, the value
	// --restart and discard each take. Both are offered for a row in any
	// phase: a divergence stops the run before its swap, and the restart
	// and the discard each accept a cutover row whose swap did not commit.
	t.Run("a divergence names the restart and the discard of its table", func(t *testing.T) {
		orders, err := statement.ParseOne("ALTER TABLE public.orders ALTER COLUMN id TYPE bigint")
		require.NoError(t, err)
		divergence := &checksum.DivergenceError{Report: checksum.Report{Chunks: 3, Mismatches: []checksum.Mismatch{{}}}}
		v, _ := copySwapRunVerdict(orders, holdSlot, fmt.Errorf("run public.orders: %w", divergence))
		assert.Equal(t, "the copy-and-swap run stopped: run public.orders: "+divergence.Error()+"; "+
			"the shadow did not match the source, so running the same statement again would verify the same copy and stop here again; "+
			"either correct the data or the statement and start the run over with the restart acknowledgement (--restart public.orders), "+
			"which drops the shadow, drops the replication slot, deletes the checkpoint row, and runs the change from the start, "+
			"or abandon the run without running the change with pg-sprite discard public.orders", v.Detail)
	})

	t.Run("a quiesced divergence names the fence as the hold to release", func(t *testing.T) {
		divergence := &checksum.DivergenceError{Report: checksum.Report{Chunks: 1, Mismatches: []checksum.Mismatch{{}}}}
		v, _ := copySwapRunVerdict(st, holdFence, divergence)
		assert.Contains(t, v.Detail, "takes the write fence off the source")
		assert.NotContains(t, v.Detail, "replication slot")
		assert.True(t, v.WritesBlocked, "the failed verdict says the run took the table offline for writes")
	})

	t.Run("a value the new type will not hold is an abandoned run coded as a data fault", func(t *testing.T) {
		// 22001 string_data_right_truncation: a varchar(10) retype over a
		// longer value. The copy would meet the same row on every rerun,
		// so the Runner discarded the run before returning; the detail
		// says what is gone and that the corrected statement starts from
		// the beginning — there is no row to resume and nothing for
		// --restart to discard.
		tooLong := &pgconn.PgError{Code: "22001", Message: "value too long for type character varying(10)"}
		runErr := &schemachange.AbandonedError{Schema: "billing", Table: "orders", Fault: fmt.Errorf("copy chunk: %w", tooLong)}
		v, err := copySwapRunVerdict(st, holdFence, runErr)
		assert.ErrorIs(t, err, runErr)
		assert.Equal(t, verdict.OutcomeFailed, v.Outcome)
		assert.Equal(t, string(executor.CodeDataFault), v.Code)
		assert.Contains(t, v.Detail, "the run was abandoned")
		assert.Contains(t, v.Detail, "the write fence is off the source", "a quiesced run's hold was its fence")
		assert.Contains(t, v.Detail, "starts from the beginning")
		assert.NotContains(t, v.Detail, "--restart")
		assert.NotContains(t, v.Detail, "resumes")
		assert.True(t, v.Abandoned, "the verdict says the run was discarded without the consumer reading the detail")
	})

	t.Run("a constraint the copied rows break is an abandoned run that names the slot as released", func(t *testing.T) {
		// 23502 not_null_violation: a re-added NOT NULL column with no
		// default fills from NULL on the first chunk.
		notNull := &pgconn.PgError{Code: "23502", Message: "null value in column violates not-null constraint"}
		runErr := &schemachange.AbandonedError{Schema: "billing", Table: "orders", Fault: fmt.Errorf("copy chunk: %w", notNull)}
		v, _ := copySwapRunVerdict(st, holdSlot, runErr)
		assert.Equal(t, string(executor.CodeDataFault), v.Code)
		assert.Contains(t, v.Detail, "the run was abandoned")
		assert.Contains(t, v.Detail, "its replication slot is dropped", "a live run's hold was its slot")
		assert.NotContains(t, v.Detail, "--restart")
		assert.True(t, v.Abandoned)
	})

	t.Run("a data fault whose abandon did not finish is coded as a data fault with the restart remedy", func(t *testing.T) {
		// The Runner joins the discard's failure behind the fault; the row
		// still stands as far as the discard got, so the operator finishes
		// the discard with the restart acknowledgement. The code still
		// names the fault, since that is what the operator corrects.
		tooLong := &pgconn.PgError{Code: "22001", Message: "value too long for type character varying(10)"}
		runErr := errors.Join(fmt.Errorf("copy chunk: %w", tooLong), errors.New("abandon run on billing.orders: drop shadow: connection reset"))
		v, err := copySwapRunVerdict(st, holdFence, runErr)
		assert.ErrorIs(t, err, runErr)
		assert.Equal(t, string(executor.CodeDataFault), v.Code)
		assert.Contains(t, v.Detail, "could not be abandoned")
		assert.Contains(t, v.Detail, "start the run over")
		assert.Contains(t, v.Detail, "takes the write fence off the source", "a quiesced run's hold is its fence")
		assert.Contains(t, v.Detail, "(--restart billing.orders)", "the restart names the table")
		assert.Contains(t, v.Detail, "pg-sprite discard billing.orders", "the discard finishes what the abandon began")
		assert.NotContains(t, v.Detail, "resumes")
		assert.False(t, v.Abandoned, "the same code as an abandoned run, told apart by the typed field")
	})

	t.Run("a server fault outside the data classes is resumed", func(t *testing.T) {
		// 57P01 admin_shutdown: the server went away under the copy; the
		// rows are not at fault and the next run carries on from the row.
		shutdown := &pgconn.PgError{Code: "57P01", Message: "terminating connection due to administrator command"}
		v, _ := copySwapRunVerdict(st, holdSlot, fmt.Errorf("copy chunk: %w", shutdown))
		assert.Contains(t, v.Detail, "resumes from the row")
		assert.NotContains(t, v.Detail, "abandon")
	})

	t.Run("a stop a rerun clears says the slot stays until it resumes", func(t *testing.T) {
		v, err := copySwapRunVerdict(st, holdSlot, fmt.Errorf("copy: %w", context.Canceled))
		require.Error(t, err)
		assert.Contains(t, v.Detail, "replication slot stays")
		assert.Contains(t, v.Detail, "resumes from the row")
		assert.NotContains(t, v.Detail, "abandon")
	})

	t.Run("a quiesced stop a rerun clears says the fence stays until it resumes", func(t *testing.T) {
		v, _ := copySwapRunVerdict(st, holdFence, fmt.Errorf("copy: %w", context.Canceled))
		assert.Contains(t, v.Detail, "fenced against writes")
		assert.Contains(t, v.Detail, "resumes from the row")
	})

	t.Run("a quiesced stop whose fence no longer stands says the table takes writes until it resumes", func(t *testing.T) {
		v, _ := copySwapRunVerdict(st, holdRowOnly, fmt.Errorf("copy: %w", context.Canceled))
		assert.False(t, v.WritesBlocked, "the catalog shows no fence on the table")
		assert.Contains(t, v.Detail, "no write fence stands on it")
		assert.Contains(t, v.Detail, "resumes from the row")
		assert.NotContains(t, v.Detail, "fenced against writes")
	})

	// A run refused at the table lock another session holds never reached
	// the table, so it claims neither that session's fence nor its row,
	// whatever hold it was handed.
	t.Run("a run refused at a held lock claims no fence and no row", func(t *testing.T) {
		held := fmt.Errorf("migrate: %w", &dbconn.TableLockHeldError{Schema: "billing", Table: "orders"})
		for _, hold := range []sourceHold{holdFence, holdRowOnly, holdNone} {
			v, _ := copySwapRunVerdict(st, hold, held)
			assert.False(t, v.WritesBlocked, "hold %d: this run placed no fence", hold)
			assert.Contains(t, v.Detail, "another session holds the table's lock", "hold %d", hold)
			assert.NotContains(t, v.Detail, "resumes from the row", "hold %d: this run saved no row", hold)
		}
	})

	// A refusal over a row whose fence the catalog no longer shows says the
	// table takes writes, and does not call it fenced.
	t.Run("a refusal over a row with no fence says the table takes writes", func(t *testing.T) {
		refused := &schemachange.RefusalError{Cause: schemachange.CauseResumeRowMismatch, Detail: "the row does not describe the table"}
		v, err := copySwapRunVerdict(st, holdRowOnly, refused)
		require.NoError(t, err)
		assert.False(t, v.WritesBlocked)
		assert.Contains(t, v.Detail, "no write fence stands on the source, so the table takes writes")
		assert.NotContains(t, v.Detail, "stays fenced")
	})

	t.Run("a blocked-writes run stopped before its fence names no hold and resumes nothing", func(t *testing.T) {
		v, _ := copySwapRunVerdict(st, holdNone, fmt.Errorf("acquire table lock: %w", context.Canceled))
		assert.False(t, v.WritesBlocked, "the table kept taking writes")
		assert.Contains(t, v.Detail, "kept taking writes")
		assert.Contains(t, v.Detail, "starts from the beginning")
		assert.NotContains(t, v.Detail, "fenced against writes")
		assert.NotContains(t, v.Detail, "resumes from the row")
	})

	// The Runner returns the lock's refusal as it stands: the session runs
	// as a role without pg_read_all_stats, so the run took no lock and
	// started nothing, whichever hold a live or a quiesced run would have
	// taken. The code is the one a partitioned build's unconfirmable lock
	// carries, since the remedy is the same, and the detail claims no
	// checkpoint row, slot, or resume.
	for _, run := range []struct {
		name string
		hold sourceHold
	}{
		{name: "a live run", hold: holdSlot},
		{name: "a blocked-writes run", hold: holdNone},
	} {
		t.Run(run.name+" whose lock session cannot read its own start is coded table-lock-unconfirmed", func(t *testing.T) {
			runErr := fmt.Errorf("read the table lock session for billing.orders: %w", dbconn.ErrSessionStartHidden)
			v, err := copySwapRunVerdict(st, run.hold, runErr)
			assert.ErrorIs(t, err, dbconn.ErrSessionStartHidden)
			assert.Equal(t, verdict.OutcomeFailed, v.Outcome)
			assert.Equal(t, string(executor.CodeTableLockUnconfirmed), v.Code)
			assert.Equal(t, verdict.CauseNone, v.Cause)
			assert.False(t, v.WritesBlocked)
			assert.False(t, v.Abandoned)
			assert.Contains(t, v.Detail, "table lock was never taken")
			assert.NotContains(t, v.Detail, "replication slot")
			assert.NotContains(t, v.Detail, "resumes from the row")
			assert.NotContains(t, v.Detail, "starts from the beginning")
		})
	}

	// The same error from the swap's own backend read comes after the
	// copy, inside a cutover that rolled back, so the row and the slot the
	// run made remain and the detail says the rerun resumes from the row.
	t.Run("a swap backend that cannot read its own start keeps the resume remedy", func(t *testing.T) {
		runErr := fmt.Errorf("cutover: %w: %w", schemachange.ErrCutoverRolledBack, dbconn.ErrSessionStartHidden)
		v, err := copySwapRunVerdict(st, holdSlot, runErr)
		assert.ErrorIs(t, err, dbconn.ErrSessionStartHidden)
		assert.Equal(t, string(executor.CodeTableLockUnconfirmed), v.Code)
		assert.Contains(t, v.Detail, "replication slot stays")
		assert.Contains(t, v.Detail, "resumes from the row")
		assert.NotContains(t, v.Detail, "table lock was never taken")
	})

	// A slot lag stop's detail is built from the slot's figures: a lead
	// line with the measure that crossed and what stayed, the rerun under
	// the suggested ceiling or the discard, what the cause means, and the
	// disk check a raised ceiling meets. It names the CLI's flags and none
	// of the library's options, and the same figures ride on SlotLag. The
	// figures are those of a 3M-row table stopped under a 64 MiB ceiling:
	// 238.7 MiB retained suggests 512 MiB, twice it rounded up to a power
	// of two.
	t.Run("a slot over the ceiling on retained WAL suggests a ceiling and names the transaction to look for", func(t *testing.T) {
		lag := &decode.SlotLagExceededError{Slot: "pgsprite_x", Cause: decode.SlotLagWALRetained,
			Retained: 250_295_091, Unconfirmed: 1 << 20, Ceiling: 64 << 20}
		v, err := copySwapRunVerdict(st, holdSlot, fmt.Errorf("run billing.orders: catch-up on billing.orders: %w", lag))
		assert.ErrorIs(t, err, decode.ErrSlotLagCeiling)
		assert.Equal(t, verdict.OutcomeFailed, v.Outcome)
		assert.Equal(t, string(executor.CodeSlotLagExceeded), v.Code)
		assert.Equal(t, verdict.CauseSlotLagWALRetained, v.Cause)
		assert.Equal(t, "stopped: slot pgsprite_x holds 238.7 MiB of WAL, over the 64 MiB slot-lag ceiling; the checkpoint row and the slot stay.\n"+
			"Rerun the same statement with --slot-lag-ceiling 512MiB to resume, or run pg-sprite discard billing.orders to drop the run and free the WAL.\n"+
			"The stream kept up (1 MiB behind); the server held the WAL back: "+
			"an open or prepared write transaction on the source (see pg_stat_activity, pg_prepared_xacts), "+
			"or more writes per release interval than the ceiling holds. "+
			"Ending such a transaction also lets the run resume under the same ceiling.\n"+
			"The resume checks the new ceiling against --free-disk, less the WAL the slot holds; pass the space free now, and leave room for about 3 times the new ceiling, which the slot can reach before the run stops.",
			v.Detail)
		assert.Equal(t, &verdict.SlotLag{Slot: "pgsprite_x", RetainedBytes: 250_295_091, UnconfirmedBytes: 1 << 20,
			CeilingBytes: 64 << 20, SuggestedCeilingBytes: 512 << 20, Resumable: true}, v.SlotLag)
	})

	t.Run("a slot past the hard limit names the limit and the transaction to look for", func(t *testing.T) {
		lag := &decode.SlotLagExceededError{Slot: "pgsprite_x", Cause: decode.SlotLagWALRetainedHardLimit,
			Retained: 4 << 30, Unconfirmed: 1 << 20, Ceiling: 1 << 30}
		v, err := copySwapRunVerdict(st, holdSlot, fmt.Errorf("catch up: %w", lag))
		assert.ErrorIs(t, err, decode.ErrSlotLagCeiling)
		assert.Equal(t, string(executor.CodeSlotLagExceeded), v.Code)
		assert.Equal(t, verdict.CauseSlotLagWALRetainedHardLimit, v.Cause)
		assert.Equal(t, "stopped: slot pgsprite_x holds 4 GiB of WAL, past 3 times the 1 GiB slot-lag ceiling; the checkpoint row and the slot stay.\n"+
			"Rerun the same statement with --slot-lag-ceiling 8GiB to resume, or run pg-sprite discard billing.orders to drop the run and free the WAL.\n"+
			"The stream kept up (1 MiB behind); the slot passed the hard limit before the server released WAL: "+
			"an open or prepared write transaction on the source (see pg_stat_activity, pg_prepared_xacts), "+
			"or writes faster than the server releases WAL. "+
			"Ending such a transaction also lets the run resume under the same ceiling.\n"+
			"The resume checks the new ceiling against --free-disk, less the WAL the slot holds; pass the space free now, and leave room for about 3 times the new ceiling, which the slot can reach before the run stops.",
			v.Detail)
		assert.Equal(t, int64(8<<30), v.SlotLag.SuggestedCeilingBytes)
	})

	// A stream that fell behind leaves its slot holding more unconfirmed
	// WAL than the ceiling, which refuses a resume under the same ceiling
	// before it starts, so the suggestion is one that resume admits, and the
	// cause line names the refusal, the hand drop of the slot, and a run of
	// deadlocked flushes in progress at the stop.
	t.Run("a stream behind the ceiling suggests a ceiling a resume admits and names the hand drop", func(t *testing.T) {
		lag := &decode.SlotLagExceededError{Slot: "pgsprite_x", Cause: decode.SlotLagStreamBehind,
			Retained: 300 << 20, Unconfirmed: 290 << 20, Ceiling: 64 << 20,
			Deadlocks: decode.CatchupDeadlocks{Consecutive: 2}}
		v, err := copySwapRunVerdict(st, holdSlot, fmt.Errorf("catch up: %w", lag))
		assert.ErrorIs(t, err, decode.ErrSlotLagCeiling)
		assert.Equal(t, string(executor.CodeSlotLagExceeded), v.Code)
		assert.Equal(t, verdict.CauseSlotLagStreamBehind, v.Cause)
		assert.Equal(t, "stopped: slot pgsprite_x has 290 MiB of WAL its stream has not confirmed, over the 64 MiB slot-lag ceiling; the checkpoint row and the slot stay.\n"+
			"Rerun the same statement with --slot-lag-ceiling 1GiB to resume, or run pg-sprite discard billing.orders to drop the run and free the WAL.\n"+
			"The source's writes outran the stream; the slot keeps that WAL and grows while the run is stopped, "+
			"and a resume is refused while the slot holds more unconfirmed WAL than its ceiling, so resume soon. "+
			"Dropping the slot by hand (pg_drop_replication_slot('pgsprite_x')) keeps the copy for a fresh slot. "+
			"The catch-up's flushes into the shadow were also deadlocking with the copy (2 in a row); that must ease too.\n"+
			"The resume checks the new ceiling against --free-disk, less the WAL the slot holds; pass the space free now, and leave room for about 3 times the new ceiling, which the slot can reach before the run stops.",
			v.Detail)
		assert.Greater(t, v.SlotLag.SuggestedCeilingBytes, lag.Unconfirmed, "the suggested ceiling admits the resume")
		js, err := v.JSON()
		require.NoError(t, err)
		assert.Contains(t, js, `"code": "slot-lag-exceeded"`)
		assert.Contains(t, js, `"cause": "stream-behind"`)
		assert.Contains(t, js, `"suggested_ceiling_bytes": 1073741824`)
	})

	// The Runner joins a failure to release the table lock with the error
	// that stopped the run. The detail built from the slot's figures still
	// names that failure on a line of its own, and says nothing more for a
	// clean stop.
	t.Run("a slot lag stop joined with a lock release failure names the failure", func(t *testing.T) {
		lag := &decode.SlotLagExceededError{Slot: "pgsprite_x", Cause: decode.SlotLagWALRetained,
			Retained: 2 << 30, Unconfirmed: 1 << 20, Ceiling: 1 << 30}
		runErr := errors.Join(
			fmt.Errorf("run billing.orders: catch-up: %w", lag),
			errors.New("release table lock: connection closed"))
		v, err := copySwapRunVerdict(st, holdSlot, runErr)
		assert.ErrorIs(t, err, decode.ErrSlotLagCeiling)
		assert.Equal(t, string(executor.CodeSlotLagExceeded), v.Code)
		require.NotNil(t, v.SlotLag)
		lines := strings.Split(v.Detail, "\n")
		assert.Equal(t, "The run also failed: release table lock: connection closed.", lines[len(lines)-1])

		clean, _ := copySwapRunVerdict(st, holdSlot, fmt.Errorf("run billing.orders: catch-up: %w", lag))
		assert.NotContains(t, clean.Detail, "also failed")
	})

	// A slot lag stop carried beside a code that outranks it keeps that
	// code's detail and carries no slot figures: the figures describe a
	// resume the outranking stop does not offer.
	t.Run("a slot lag stop beside a cancellation carries no slot figures", func(t *testing.T) {
		lag := &decode.SlotLagExceededError{Slot: "pgsprite_x", Cause: decode.SlotLagWALRetained,
			Retained: 2 << 30, Unconfirmed: 1 << 20, Ceiling: 1 << 30}
		v, _ := copySwapRunVerdict(st, holdSlot, errors.Join(lag, context.Canceled))
		assert.Equal(t, string(executor.CodeCancelledByCaller), v.Code)
		assert.Nil(t, v.SlotLag)
		assert.Contains(t, v.Detail, "the copy-and-swap run stopped: ")
	})

	// A resume refused for the slot's backlog is a refused verdict, not a
	// stop. Its detail is built from the slot's figures the refusal
	// carries and names the flags the CLI operator acts on, each remedy
	// once, without the library's own remedy text. The restart and the
	// discard name the resolved table, the value each command takes; the
	// refusal never leaves a cutover row, so the discard is always offered.
	t.Run("a resume refused for its slot's backlog names the ceiling to raise, the restart, and the discard of its table", func(t *testing.T) {
		orders, err := statement.ParseOne("ALTER TABLE public.orders ALTER COLUMN id TYPE bigint")
		require.NoError(t, err)
		refused := &schemachange.RefusalError{Cause: schemachange.CauseResumeSlotBacklog, Detail: "the library's account, with a SlotLagCeiling remedy"}
		backlog := &schemachange.SlotBacklogError{Slot: "pgsprite_x", Unconfirmed: 200 << 20, Ceiling: 128 << 20}
		v, err := copySwapRunVerdict(orders, holdSlot, fmt.Errorf("run: %w: %w", refused, backlog))
		require.NoError(t, err)
		assert.Equal(t, verdict.OutcomeRefused, v.Outcome)
		assert.Equal(t, verdict.ClassEnvironmental, v.Class)
		assert.Equal(t, verdict.Cause(schemachange.CauseResumeSlotBacklog), v.Cause)
		assert.Equal(t, "slot pgsprite_x holds 209715200 bytes of WAL its stream has not confirmed, over the 134217728-byte slot-lag ceiling, "+
			"so the resume was refused before its stream opened: no shadow row was cleared or copied and the slot confirmed nothing; "+
			"the checkpoint row remains and its replication slot stays and pins WAL on the server: "+
			"to resume, raise the slot-lag ceiling (--slot-lag-ceiling SIZE) with margin above the slot's unconfirmed WAL as pg_replication_slots reads it then, "+
			"since the stopped slot keeps adding to it; "+
			"the resume counts that ceiling against --free-disk beside the shadow, less the shadow already built and the WAL the slot already retains, so pass the free space the volume has now; "+
			"or drop the slot by hand (pg_drop_replication_slot), which keeps the shadow and the checkpoint row, so the next run reconciles with a fresh slot instead of copying everything again; "+
			"or start the run over with the restart acknowledgement (--restart public.orders), which drops the shadow, drops the replication slot, "+
			"deletes the checkpoint row, and runs the change from the start, checked against --free-disk as a fresh run; "+
			"or abandon the run without running the change with pg-sprite discard public.orders, which drops the shadow, the replication slot, and the checkpoint row", v.Detail)
	})

	// A later run refused while an earlier run's retained source stands
	// is told the same DROP TABLE the earlier run's verdict gave, not the
	// library's DropOldTable, which a CLI operator cannot call.
	t.Run("a run refused for a standing retained source names its DROP TABLE", func(t *testing.T) {
		refused := &schemachange.RefusalError{Cause: schemachange.CauseResumeTerminal, Detail: "the library's account, with a DropOldTable remedy"}
		retained := &schemachange.RetainedSourceError{Schema: "public", Table: schemachange.OldName("public", "orders")}
		v, err := copySwapRunVerdict(st, holdSlot, fmt.Errorf("run: %w: %w", refused, retained))
		require.NoError(t, err)
		assert.Equal(t, verdict.OutcomeRefused, v.Outcome)
		assert.Equal(t, verdict.Cause(schemachange.CauseResumeTerminal), v.Cause)
		assert.Equal(t, `an earlier copy-and-swap run of this table kept its retained source as "public"."_pgsprite_c74da4a21f58f903_old" `+
			`and its rollback window is still open; DROP TABLE "public"."_pgsprite_c74da4a21f58f903_old" removes it with its indexes `+
			`once it is no longer needed, and a later copy-and-swap of this table is refused until then; nothing was executed`, v.Detail)
	})

	// The CLI's account of a backlog refusal needs the slot's figures, so
	// a refusal of that cause that carries none is a broken contract with
	// the library, not a verdict.
	t.Run("a backlog refusal without the slot's figures is an invariant violation", func(t *testing.T) {
		refused := &schemachange.RefusalError{Cause: schemachange.CauseResumeSlotBacklog, Detail: "no figures"}
		_, err := copySwapRunVerdict(st, holdSlot, fmt.Errorf("run: %w", refused))
		assert.ErrorIs(t, err, executor.ErrInvariantViolation)
	})

	// A resume refused because the table changed under the stopped run is
	// an environmental refusal whose detail names what the run leaves and
	// the two commands past it, and none of the library's option names.
	liveStanding := &schemachange.StandingRunError{Schema: "public", Table: "c200", Shadow: "_pgsprite_c200_new", Hold: schemachange.HoldReplicationSlot,
		Slot: "pgsprite_c200", Publication: "pgsprite_c200", Phase: checkpoint.PhaseVerifying}
	t.Run("a resume refused for a changed source names the leftovers and the restart and discard commands", func(t *testing.T) {
		refused := &schemachange.RefusalError{Cause: schemachange.CauseResumeSourceChanged, Detail: "the library's account, with a RunOptions.Restart remedy"}
		v, err := copySwapRunVerdict(st, holdSlot, fmt.Errorf("run: %w: %w", refused, liveStanding))
		require.NoError(t, err)
		assert.Equal(t, verdict.OutcomeRefused, v.Outcome)
		assert.Equal(t, verdict.ClassEnvironmental, v.Class)
		assert.Equal(t, verdict.Cause(schemachange.CauseResumeSourceChanged), v.Cause)
		assert.Equal(t, "public.c200 changed since this run built its shadow (for example a column or index added by hand); "+
			"the stopped run cannot resume, and it leaves shadow table public._pgsprite_c200_new, "+
			"replication slot pgsprite_c200, which retains WAL on the server until it is dropped, publication pgsprite_c200, "+
			"and the checkpoint row in phase verifying; "+
			"start over by running the same pg-sprite migrate command with --restart public.c200, "+
			"or abandon the run without running the change with pg-sprite discard public.c200", v.Detail)
	})

	t.Run("a changed-source refusal without what the run leaves is an invariant violation", func(t *testing.T) {
		refused := &schemachange.RefusalError{Cause: schemachange.CauseResumeSourceChanged, Detail: "nothing named"}
		_, err := copySwapRunVerdict(st, holdSlot, fmt.Errorf("run: %w", refused))
		assert.ErrorIs(t, err, executor.ErrInvariantViolation)
	})

	// A run the cutover gate stopped on drift keeps the gate's account
	// and adds what the run leaves and the two commands past it.
	t.Run("a cutover stopped on schema drift names the leftovers and the restart and discard commands", func(t *testing.T) {
		refused := &schemachange.RefusalError{Cause: schemachange.CauseSchemaDrift, Detail: "source public.c200 changed shape since the shadow was built"}
		v, err := copySwapRunVerdict(st, holdSlot, fmt.Errorf("run: %w; %w", refused, liveStanding))
		require.NoError(t, err)
		assert.Equal(t, verdict.ClassEnvironmental, v.Class)
		assert.Equal(t, verdict.Cause(schemachange.CauseSchemaDrift), v.Cause)
		assert.Equal(t, refused.Error()+"; the run stopped and leaves shadow table public._pgsprite_c200_new, "+
			"replication slot pgsprite_c200, which retains WAL on the server until it is dropped, publication pgsprite_c200, "+
			"and the checkpoint row in phase verifying; "+
			"start over by running the same pg-sprite migrate command with --restart public.c200, "+
			"or abandon the run without running the change with pg-sprite discard public.c200", v.Detail)
	})

	t.Run("a cutover stopped on drift by a run that blocked writes names the fence it leaves", func(t *testing.T) {
		refused := &schemachange.RefusalError{Cause: schemachange.CauseFidelityDrift, Detail: "source public.c200 metadata changed since the shadow was built: grants"}
		fenced := &schemachange.StandingRunError{Schema: "public", Table: "c200", Shadow: "_pgsprite_c200_new", Hold: schemachange.HoldWriteFence, Phase: checkpoint.PhaseVerifying}
		v, err := copySwapRunVerdict(st, holdFence, fmt.Errorf("run: %w; %w", refused, fenced))
		require.NoError(t, err)
		assert.True(t, v.WritesBlocked)
		assert.Contains(t, v.Detail, "leaves shadow table public._pgsprite_c200_new, the write fence on public.c200, and the checkpoint row in phase verifying")
		assert.Contains(t, v.Detail, "--restart public.c200")
		assert.Contains(t, v.Detail, "pg-sprite discard public.c200")
		assert.NotContains(t, v.Detail, "RunOptions")
		// The run cannot resume, so the fence's closing note names only the
		// two ways past it.
		assert.True(t, strings.HasSuffix(v.Detail, "; the checkpoint row remains and the source stays fenced against writes until the run is started over or discarded"), v.Detail)
	})

	// A run refused over a catalog changed under its conversions goes on
	// once the change is undone, so the detail names that resume before
	// the two commands past the run, beside what the run leaves.
	t.Run("a run refused on conversion drift names the resume, the leftovers, and the restart and discard commands", func(t *testing.T) {
		refused := &schemachange.RefusalError{Cause: schemachange.CauseCopyConversionDrift, Detail: "the objects the conversion expressions resolve among have changed"}
		v, err := copySwapRunVerdict(st, holdSlot, fmt.Errorf("run: %w; %w", refused, liveStanding))
		require.NoError(t, err)
		assert.Equal(t, verdict.Cause(schemachange.CauseCopyConversionDrift), v.Cause)
		assert.Equal(t, refused.Error()+"; the run stopped and leaves shadow table public._pgsprite_c200_new, "+
			"replication slot pgsprite_c200, which retains WAL on the server until it is dropped, publication pgsprite_c200, "+
			"and the checkpoint row in phase verifying; "+
			"to resume, undo the change to the functions, operators, types, or collations the conversion expressions name and run the same pg-sprite migrate command again, or "+
			"start over by running the same pg-sprite migrate command with --restart public.c200, "+
			"or abandon the run without running the change with pg-sprite discard public.c200", v.Detail)
	})

	// A resume refused on a changed shadow or a held slot names what the
	// run leaves and the commands past it; a row-mismatch that names
	// nothing, a row that is not this table's run, keeps the refusal's
	// own account.
	t.Run("a resume refused on a changed shadow or a held slot names the leftovers and the commands", func(t *testing.T) {
		for _, cause := range []schemachange.RefusalCause{schemachange.CauseResumeRowMismatch, schemachange.CauseResumeSlotHeld} {
			refused := &schemachange.RefusalError{Cause: cause, Detail: "the library's account"}
			v, err := copySwapRunVerdict(st, holdSlot, fmt.Errorf("run: %w; %w", refused, liveStanding))
			require.NoError(t, err)
			assert.Equal(t, verdict.Cause(cause), v.Cause)
			assert.Contains(t, v.Detail, "leaves shadow table public._pgsprite_c200_new, replication slot pgsprite_c200")
			assert.Contains(t, v.Detail, "--restart public.c200")
			assert.Contains(t, v.Detail, "pg-sprite discard public.c200")
			assert.NotContains(t, v.Detail, "RunOptions")
		}
		refused := &schemachange.RefusalError{Cause: schemachange.CauseResumeRowMismatch, Detail: "checkpoint row names slot pgsprite_other"}
		v, err := copySwapRunVerdict(st, holdSlot, fmt.Errorf("run: %w", refused))
		require.NoError(t, err)
		assert.Equal(t, "run: "+refused.Error(), v.Detail)
	})

	// A changed shadow cannot be resumed, so a run that blocked writes says
	// its fence stands until the run is started over or discarded, not
	// until a resume that the refusal rules out.
	t.Run("a blocked-writes resume refused on a changed shadow offers no resume", func(t *testing.T) {
		refused := &schemachange.RefusalError{Cause: schemachange.CauseResumeRowMismatch, Detail: "the library's account"}
		fenced := &schemachange.StandingRunError{Schema: "public", Table: "c200", Shadow: "_pgsprite_c200_new", Hold: schemachange.HoldWriteFence, Phase: checkpoint.PhaseVerifying}
		v, err := copySwapRunVerdict(st, holdFence, fmt.Errorf("run: %w; %w", refused, fenced))
		require.NoError(t, err)
		assert.True(t, strings.HasSuffix(v.Detail, "; the checkpoint row remains and the source stays fenced against writes until the run is started over or discarded"), v.Detail)
	})

	// A copy that meets drift while its checkpoint save also fails joins the
	// two; the save's failure tells the reader the row may be behind what
	// ran, so the detail keeps it beside the refusal's account, once, and
	// leaves out the wrapper that only frames the two.
	t.Run("a failure joined beside the refusal stays in the detail", func(t *testing.T) {
		refused := &schemachange.RefusalError{Cause: schemachange.CauseCopyConversionDrift, Detail: "copy refused"}
		saveErr := fmt.Errorf("save checkpoint row: %w", errors.New("connection reset"))
		copyErr := fmt.Errorf("copy public.c200: %w", errors.Join(refused, saveErr))
		v, err := copySwapRunVerdict(st, holdSlot, fmt.Errorf("run: %w; %w", copyErr, liveStanding))
		require.NoError(t, err)
		assert.Contains(t, v.Detail, refused.Error()+"; the stop also met: save checkpoint row: connection reset; the run stopped and leaves shadow table")
	})

	// What the stopped run leaves rides on the verdict typed as well as in
	// the detail, so a host that reads --json can warn that a slot retains
	// WAL without parsing prose. A live run's slot is named as
	// pg_replication_slots names it and its publication quoted, as DROP
	// PUBLICATION takes it.
	liveStandingRun := &verdict.StandingRun{
		Shadow:      `"public"."_pgsprite_c200_new"`,
		Hold:        verdict.StandingHoldSlot,
		Slot:        "pgsprite_c200",
		Publication: `"pgsprite_c200"`,
		Phase:       "verifying",
	}
	t.Run("a resume refused on a held slot carries the slot and publication it leaves", func(t *testing.T) {
		refused := &schemachange.RefusalError{Cause: schemachange.CauseResumeSlotHeld, Detail: "slot pgsprite_c200 is held by backend 4123"}
		v, err := copySwapRunVerdict(st, holdSlot, fmt.Errorf("run: %w; %w", refused, liveStanding))
		require.NoError(t, err)
		assert.Equal(t, verdict.Cause(schemachange.CauseResumeSlotHeld), v.Cause)
		assert.Equal(t, liveStandingRun, v.StandingRun)
	})

	t.Run("a refusal of a run that blocked writes carries its write fence and no slot", func(t *testing.T) {
		refused := &schemachange.RefusalError{Cause: schemachange.CauseFidelityDrift, Detail: "source public.c200 metadata changed since the shadow was built: grants"}
		fenced := &schemachange.StandingRunError{Schema: "public", Table: "c200", Shadow: "_pgsprite_c200_new", Hold: schemachange.HoldWriteFence, Phase: checkpoint.PhaseCopying}
		v, err := copySwapRunVerdict(st, holdFence, fmt.Errorf("run: %w; %w", refused, fenced))
		require.NoError(t, err)
		assert.True(t, v.WritesBlocked)
		assert.Equal(t, &verdict.StandingRun{
			Shadow: `"public"."_pgsprite_c200_new"`,
			Hold:   verdict.StandingHoldWriteFence,
			Phase:  "copying",
		}, v.StandingRun)
	})

	// The field is what the checkpoint row records, not a catalog reading:
	// a run that blocked writes whose fence is gone from the table still
	// names its write fence, and writes_blocked says that none stands.
	t.Run("a refusal of a run whose recorded fence no longer stands carries the fence with writes not blocked", func(t *testing.T) {
		refused := &schemachange.RefusalError{Cause: schemachange.CauseFidelityDrift, Detail: "source public.c200 metadata changed since the shadow was built: grants"}
		fenced := &schemachange.StandingRunError{Schema: "public", Table: "c200", Shadow: "_pgsprite_c200_new", Hold: schemachange.HoldWriteFence, Phase: checkpoint.PhaseCopying}
		v, err := copySwapRunVerdict(st, holdRowOnly, fmt.Errorf("run: %w; %w", refused, fenced))
		require.NoError(t, err)
		assert.False(t, v.WritesBlocked)
		assert.Equal(t, &verdict.StandingRun{
			Shadow: `"public"."_pgsprite_c200_new"`,
			Hold:   verdict.StandingHoldWriteFence,
			Phase:  "copying",
		}, v.StandingRun)
	})

	// Every refusal the Runner names a stopped run beside carries the
	// field, whichever account builds its detail: the changed source's,
	// the slot backlog's figures, and the shared standing-run account.
	t.Run("every refusal that names what the run leaves carries it typed", func(t *testing.T) {
		backlog := &schemachange.SlotBacklogError{Slot: "pgsprite_c200", Unconfirmed: 200 << 20, Ceiling: 128 << 20}
		for _, cause := range []schemachange.RefusalCause{
			schemachange.CauseResumeSourceChanged, schemachange.CauseSchemaDrift, schemachange.CauseFidelityDrift,
			schemachange.CauseResumeRowMismatch, schemachange.CauseCopyConversionDrift, schemachange.CauseResumeSlotHeld,
			schemachange.CauseResumeSlotBacklog,
		} {
			t.Run(string(cause), func(t *testing.T) {
				refused := &schemachange.RefusalError{Cause: cause, Detail: "the library's account"}
				v, err := copySwapRunVerdict(st, holdSlot, fmt.Errorf("run: %w; %w; %w", refused, backlog, liveStanding))
				require.NoError(t, err)
				assert.Equal(t, verdict.Cause(cause), v.Cause)
				assert.Equal(t, liveStandingRun, v.StandingRun)
			})
		}
	})

	t.Run("a refusal that names nothing the run leaves carries no standing run", func(t *testing.T) {
		refused := &schemachange.RefusalError{Cause: schemachange.CauseResumeRowMismatch, Detail: "checkpoint row names slot pgsprite_other"}
		v, err := copySwapRunVerdict(st, holdSlot, fmt.Errorf("run: %w", refused))
		require.NoError(t, err)
		assert.Nil(t, v.StandingRun)
	})

	t.Run("a stopped run naming a hold of unknown kind is an invariant violation", func(t *testing.T) {
		refused := &schemachange.RefusalError{Cause: schemachange.CauseSchemaDrift, Detail: "source public.c200 changed shape since the shadow was built"}
		unknown := &schemachange.StandingRunError{Schema: "public", Table: "c200", Shadow: "_pgsprite_c200_new", Hold: "lease", Phase: checkpoint.PhaseVerifying}
		_, err := copySwapRunVerdict(st, holdSlot, fmt.Errorf("run: %w; %w", refused, unknown))
		assert.ErrorIs(t, err, executor.ErrInvariantViolation)
	})

	t.Run("a cancelled run is coded as cancelled by the caller", func(t *testing.T) {
		v, _ := copySwapRunVerdict(st, holdSlot, fmt.Errorf("copy: %w", context.Canceled))
		assert.Equal(t, string(executor.CodeCancelledByCaller), v.Code)
	})

	// The verdict's cause is the decode error's token, so the CLI's --json
	// and a library caller reading the error's Cause route on one string.
	t.Run("a slot lag verdict's cause is the error's own token", func(t *testing.T) {
		for _, cause := range []decode.SlotLagCause{
			decode.SlotLagStreamBehind, decode.SlotLagWALRetained, decode.SlotLagWALRetainedHardLimit,
		} {
			t.Run(string(cause), func(t *testing.T) {
				lag := &decode.SlotLagExceededError{Slot: "pgsprite_x", Cause: cause,
					Retained: 4 << 30, Unconfirmed: 2 << 30, Ceiling: 1 << 30}
				v, _ := copySwapRunVerdict(st, holdSlot, fmt.Errorf("catch up: %w", lag))
				assert.Equal(t, string(cause), string(v.Cause))
			})
		}
	})

	// The Runner joins a capture's stop with the fill's, and the catch-up
	// carries a cycle's failure beside the caller's cancellation, so a slot
	// lag stop can travel with an outcome that outranks it; the verdict
	// then carries that outcome's code and no slot lag cause. A divergence
	// needs a restart, not the resume a slot lag code invites.
	t.Run("a cancellation, a breach, a data fault, or a divergence outranks a slot lag stop", func(t *testing.T) {
		lag := &decode.SlotLagExceededError{Slot: "pgsprite_x", Cause: decode.SlotLagStreamBehind,
			Retained: 2 << 30, Unconfirmed: 2 << 30, Ceiling: 1 << 30}
		for _, tc := range []struct {
			name string
			with error
			want executor.Code
		}{
			{"cancellation", fmt.Errorf("catch up: %w", context.Canceled), executor.CodeCancelledByCaller},
			{"breach", fmt.Errorf("gate: %w", schemachange.ErrInvariantViolation), executor.CodeInvariantViolation},
			{"data fault", fmt.Errorf("copy chunk: %w", &pgconn.PgError{Code: "22001"}), executor.CodeDataFault},
			{"divergence", &checksum.DivergenceError{Report: checksum.Report{Chunks: 3, Mismatches: []checksum.Mismatch{{}}}}, executor.CodeExecutionFailed},
		} {
			t.Run(tc.name, func(t *testing.T) {
				v, _ := copySwapRunVerdict(st, holdSlot, errors.Join(lag, tc.with))
				assert.Equal(t, string(tc.want), v.Code)
				assert.Equal(t, verdict.CauseNone, v.Cause)
			})
		}

		// A stream-behind stop under the cancellation keeps its own remedy,
		// which names the table in both ways out.
		v, _ := copySwapRunVerdict(st, holdSlot, errors.Join(lag, context.Canceled))
		assert.Contains(t, v.Detail, "(--restart billing.orders)")
		assert.Contains(t, v.Detail, "pg-sprite discard billing.orders, which drops the shadow")
	})

	t.Run("a breach of the shadow's invariants is coded as an invariant violation", func(t *testing.T) {
		v, _ := copySwapRunVerdict(st, holdSlot, fmt.Errorf("gate: %w", schemachange.ErrInvariantViolation))
		assert.Equal(t, string(executor.CodeInvariantViolation), v.Code)
	})

	// Another session's name colliding in pg_type carries a 23 code, but the
	// relation it names is the server's own catalog, not the user's data: the
	// run is left to resume, not coded as a data fault.
	t.Run("a violation naming a pg_catalog relation is an execution failure", func(t *testing.T) {
		collision := fmt.Errorf("verify: %w", &pgconn.PgError{
			Code: "23505", SchemaName: "pg_catalog", TableName: "pg_type",
			ConstraintName: "pg_type_typname_nsp_index",
		})
		assert.Equal(t, executor.CodeExecutionFailed, copySwapFailureCode(collision))
		v, _ := copySwapRunVerdict(st, holdSlot, collision)
		assert.Equal(t, string(executor.CodeExecutionFailed), v.Code)
	})

	t.Run("a rolled-back swap is an execution failure", func(t *testing.T) {
		v, _ := copySwapRunVerdict(st, holdSlot, schemachange.ErrCutoverRolledBack)
		assert.Equal(t, string(executor.CodeExecutionFailed), v.Code)
	})

	t.Run("a cutover that spent its lock attempts on a reader records how many it made", func(t *testing.T) {
		holder := &executor.LingeringHolderError{PID: 4123, Table: "billing.orders", Watched: time.Second}
		exhausted := &schemachange.LockRetriesExhaustedError{Schema: "billing", Table: "orders", Attempts: 2, Last: holder}
		v, err := copySwapRunVerdict(st, holdFence, fmt.Errorf("run billing.orders: %w: %w", schemachange.ErrCutoverRolledBack, exhausted))
		require.Error(t, err)
		assert.Equal(t, string(executor.CodeBudgetLockExceeded), v.Code)
		assert.Equal(t, 2, v.Attempts, "the two attempts the run's budget allowed, not the default five")
	})

	// The swap's attempts can also run out on the server's own refusals: a
	// lock request that waited out lock_timeout (55P03) or was picked as a
	// deadlock victim (40P01). The verdict is then execution-failed, and
	// still says how many attempts ran.
	t.Run("a cutover that spent its lock attempts on the server's refusals records how many it made", func(t *testing.T) {
		for _, sqlstate := range []string{"55P03", "40P01"} {
			t.Run(sqlstate, func(t *testing.T) {
				exhausted := &schemachange.LockRetriesExhaustedError{Schema: "billing", Table: "orders", Attempts: 3,
					Last: &pgconn.PgError{Code: sqlstate}}
				v, err := copySwapRunVerdict(st, holdFence, fmt.Errorf("run billing.orders: %w: %w", schemachange.ErrCutoverRolledBack, exhausted))
				require.Error(t, err)
				assert.Equal(t, string(executor.CodeExecutionFailed), v.Code)
				assert.Equal(t, 3, v.Attempts)
			})
		}
	})

	// A catch-up that hit its slot lag ceiling while the cutover spent its
	// attempts carries both; the slot lag code outranks, and the verdict
	// reports the lag, not the attempts.
	t.Run("attempts stay off a slot lag verdict that outranks a spent cutover", func(t *testing.T) {
		lag := &decode.SlotLagExceededError{Slot: "pgsprite_x", Cause: decode.SlotLagStreamBehind,
			Retained: 2 << 30, Unconfirmed: 2 << 30, Ceiling: 1 << 30}
		exhausted := &schemachange.LockRetriesExhaustedError{Schema: "billing", Table: "orders", Attempts: 3,
			Last: &executor.LingeringHolderError{PID: 4123, Table: "billing.orders"}}
		v, _ := copySwapRunVerdict(st, holdSlot, errors.Join(lag, fmt.Errorf("%w: %w", schemachange.ErrCutoverRolledBack, exhausted)))
		assert.Equal(t, string(executor.CodeSlotLagExceeded), v.Code)
		assert.Zero(t, v.Attempts)
	})

	t.Run("a live run a reader outlasted before its cutover made no attempt", func(t *testing.T) {
		holder := &executor.LingeringHolderError{PID: 4123, Table: "billing.orders", Watched: 20 * time.Second}
		v, err := copySwapRunVerdict(st, holdSlot, fmt.Errorf("run billing.orders: cutover of billing.orders: %w", holder))
		require.Error(t, err)
		assert.Equal(t, string(executor.CodeBudgetLockExceeded), v.Code)
		assert.Zero(t, v.Attempts, "the wait ended the run before any swap attempt requested the lock")
	})
}

// The Runner returns dbconn's refusal of a table lock another session holds
// as it stands, before it creates anything: the failed verdict is coded
// table-lock-held, whichever hold the run would have taken, so a host tells
// "another run is at work, retry later" from an unexpected failure. The
// same holder seen from a working transaction after the run took its own
// lock is a breach, coded invariant-violation, and keeps the resume remedy.
func TestCopySwapRunVerdictForAHeldTableLock(t *testing.T) {
	st := parseCopySwapStatement(t)
	held := &dbconn.TableLockHeldError{
		Schema: "billing", Table: "orders",
		Holder: dbconn.TableLockHolder{PID: 4242, ApplicationName: "pg-sprite"},
	}
	elsewhere := &dbconn.TableLockHeldElsewhereError{Schema: held.Schema, Table: held.Table, Holder: held.Holder}

	for _, run := range []struct {
		name string
		hold sourceHold
	}{
		{name: "a live run", hold: holdSlot},
		{name: "a blocked-writes run", hold: holdNone},
	} {
		t.Run(run.name+" refused for a held table lock is coded table-lock-held", func(t *testing.T) {
			v, err := copySwapRunVerdict(st, run.hold, fmt.Errorf("migrate: %w", held))
			gotHeld, ok := errors.AsType[*dbconn.TableLockHeldError](err)
			require.True(t, ok, "the error beside the verdict names the holder")
			assert.Equal(t, uint32(4242), gotHeld.Holder.PID)
			assert.Equal(t, verdict.OutcomeFailed, v.Outcome)
			assert.Equal(t, string(executor.CodeTableLockHeld), v.Code)
			assert.Equal(t, verdict.CauseNone, v.Cause)
			assert.False(t, v.Abandoned)
			refused, ok := refusedForHeldTableLock(err)
			require.True(t, ok, "the run never took its lock")
			assert.Same(t, held, refused)
		})
	}

	t.Run("a held lock joined with a failed holder lookup is still table-lock-held", func(t *testing.T) {
		runErr := fmt.Errorf("migrate: %w", errors.Join(
			&dbconn.TableLockHeldError{Schema: "billing", Table: "orders"},
			errors.New("look up the table lock holder: connection reset")))
		v, _ := copySwapRunVerdict(st, holdSlot, runErr)
		assert.Equal(t, string(executor.CodeTableLockHeld), v.Code)
	})

	t.Run("a checkpoint save that sees the lock held elsewhere is an invariant violation", func(t *testing.T) {
		runErr := fmt.Errorf("run billing.orders: save checkpoint: %w", fmt.Errorf("%w (LK-1): %w", checkpoint.ErrInvariantViolation, elsewhere))
		v, _ := copySwapRunVerdict(st, holdSlot, runErr)
		assert.Equal(t, string(executor.CodeInvariantViolation), v.Code)
		_, refused := refusedForHeldTableLock(runErr)
		assert.False(t, refused, "the run took its lock before the save")
	})

	t.Run("a flush that sees the lock held elsewhere is an invariant violation", func(t *testing.T) {
		runErr := fmt.Errorf("run billing.orders: catch up: %w", fmt.Errorf("%w (LK-1): %w", dbconn.ErrInvariantViolation, elsewhere))
		v, _ := copySwapRunVerdict(st, holdSlot, runErr)
		assert.Equal(t, string(executor.CodeInvariantViolation), v.Code)
		_, refused := refusedForHeldTableLock(runErr)
		assert.False(t, refused, "the run took its lock before the flush")
	})

	// An invariant sentinel outranks the acquisition's refusal riding in
	// the same chain: the breach decides the code, never the retry.
	t.Run("an invariant violation outranks an acquisition refusal in the same chain", func(t *testing.T) {
		runErr := fmt.Errorf("run billing.orders: %w", fmt.Errorf("%w (LK-1): %w", dbconn.ErrInvariantViolation, held))
		v, _ := copySwapRunVerdict(st, holdSlot, runErr)
		assert.Equal(t, string(executor.CodeInvariantViolation), v.Code)
		_, refused := refusedForHeldTableLock(runErr)
		assert.False(t, refused, "the invariant chain is not the acquisition's refusal")
	})

	// A consumer that wraps Confirm's breach in no invariant sentinel of its
	// own still reports the lost lock as a breach: the breach is its own
	// type, not the acquisition's refusal.
	t.Run("a bare confirmation that sees the lock held elsewhere is an invariant violation", func(t *testing.T) {
		runErr := fmt.Errorf("run billing.orders: confirm the table lock: %w", elsewhere)
		v, _ := copySwapRunVerdict(st, holdSlot, runErr)
		assert.Equal(t, string(executor.CodeInvariantViolation), v.Code)
		assert.Equal(t, executor.CodeInvariantViolation, copySwapFailureCode(runErr))
		_, refused := refusedForHeldTableLock(runErr)
		assert.False(t, refused, "the run took its lock before the confirmation")
	})
}

// The remedy for a run refused over a held table lock is its own: the run
// created nothing, so it names the holder to wait for and no checkpoint
// row, hold, or resume. A breach that carries the same holder keeps the
// resume remedy of a run that took its lock.
func TestCopySwapStoppedRemedyForAHeldTableLock(t *testing.T) {
	held := &dbconn.TableLockHeldError{
		Schema: "billing", Table: "orders",
		Holder: dbconn.TableLockHolder{PID: 4242, ApplicationName: "pg-sprite"},
	}

	remedy := copySwapStoppedRemedy("billing.orders", holdSlot, fmt.Errorf("migrate: %w", held))
	assert.Equal(t, heldTableLockRemedy(held.Holder), remedy)
	assert.Contains(t, remedy, "nothing was created or changed")
	assert.Contains(t, remedy, "backend 4242")
	assert.Contains(t, remedy, "pg-sprite status")
	assert.NotContains(t, remedy, "resumes from the row")
	assert.NotContains(t, remedy, "replication slot")

	unnamed := copySwapStoppedRemedy("billing.orders", holdNone, &dbconn.TableLockHeldError{Schema: "billing", Table: "orders"})
	assert.Contains(t, unnamed, "once the holder has ended")
	assert.NotContains(t, unnamed, "starts from the beginning")

	elsewhere := &dbconn.TableLockHeldElsewhereError{Schema: held.Schema, Table: held.Table, Holder: held.Holder}
	breach := copySwapStoppedRemedy("billing.orders", holdSlot, fmt.Errorf("%w (LK-1): %w", checkpoint.ErrInvariantViolation, elsewhere))
	assert.Contains(t, breach, "resumes from the row")
	assert.NotContains(t, breach, "nothing was created or changed")
}

// The Runner returns its Result together with an error in exactly one
// case: the change is complete and its done row saved, and what came
// after failed — the host's hook handed the done row, or the release of
// the lock session. That is an executed change with a fault after it, not
// a failed run, so the fold reports the outcome and names the fault in
// the detail; an error with a row short of done is the failure it looks
// like.
func TestCopySwapOutcomeTreatsADoneRowAsExecuted(t *testing.T) {
	st := parseCopySwapStatement(t)
	releaseErr := errors.New("release table lock: connection closed")

	t.Run("a done row with a release error is executed", func(t *testing.T) {
		done := schemachange.Result{
			Checkpoint:      checkpoint.Checkpoint{Phase: checkpoint.PhaseDone},
			Verification:    checksum.Report{Rows: 7, Chunks: 1, Unsettled: 1, Carried: 2},
			OldTableDropped: true,
		}
		v, err := copySwapOutcome(st, holdSlot, done, releaseErr)
		require.NoError(t, err)
		assert.Equal(t, verdict.OutcomeExecutedViaCopyAndSwap, v.Outcome)
		assert.Empty(t, v.Code)
		assert.Contains(t, v.Detail, "verified 7 rows in 1 chunks")
		assert.Contains(t, v.Detail, "the run then returned: release table lock: connection closed")
		assert.Equal(t, &verdict.Verification{Rows: 7, Chunks: 1, Unsettled: 1, Carried: 2}, v.Verification,
			"the pass's figures ride the verdict whatever failed after the done row")
	})

	t.Run("a done row without an error carries no release wording", func(t *testing.T) {
		done := schemachange.Result{Checkpoint: checkpoint.Checkpoint{Phase: checkpoint.PhaseDone}}
		v, err := copySwapOutcome(st, holdSlot, done, nil)
		require.NoError(t, err)
		assert.Equal(t, verdict.OutcomeExecutedViaCopyAndSwap, v.Outcome)
		assert.NotContains(t, v.Detail, "the run then returned")
		assert.False(t, v.WritesBlocked, "a live run's verdict does not claim the table was offline")
		assert.Empty(t, v.SwapLSN, "a run whose proof carries no swap position reports none")
	})

	t.Run("the swap's WAL position is rendered as pg_lsn text", func(t *testing.T) {
		done := schemachange.Result{
			Checkpoint: checkpoint.Checkpoint{Phase: checkpoint.PhaseDone},
			Swapped:    schemachange.SwapProof{SwapPosition: 0x1_00A2B3C8},
			SwapProven: true,
		}
		v, err := copySwapOutcome(st, holdSlot, done, nil)
		require.NoError(t, err)
		assert.Equal(t, "1/A2B3C8", v.SwapLSN)
	})

	t.Run("a done row without a verification pass carries no verification", func(t *testing.T) {
		done := schemachange.Result{Checkpoint: checkpoint.Checkpoint{Phase: checkpoint.PhaseDone}}
		v, err := copySwapOutcome(st, holdSlot, done, nil)
		require.NoError(t, err)
		assert.Nil(t, v.Verification, "a run resumed after its swap made no pass to report")
	})

	t.Run("a pass that compared a chunk of no rows still reports its figures", func(t *testing.T) {
		done := schemachange.Result{
			Checkpoint:   checkpoint.Checkpoint{Phase: checkpoint.PhaseDone},
			Verification: checksum.Report{Chunks: 1},
		}
		v, err := copySwapOutcome(st, holdSlot, done, nil)
		require.NoError(t, err)
		assert.Equal(t, &verdict.Verification{Chunks: 1}, v.Verification,
			"whether a pass ran is keyed on the chunks it compared, not the rows it hashed")
	})

	t.Run("a block-writes done row is marked writes-blocked", func(t *testing.T) {
		done := schemachange.Result{Checkpoint: checkpoint.Checkpoint{Phase: checkpoint.PhaseDone}}
		v, err := copySwapOutcome(st, holdFence, done, nil)
		require.NoError(t, err)
		assert.Equal(t, verdict.OutcomeExecutedViaCopyAndSwap, v.Outcome)
		assert.True(t, v.WritesBlocked, "the executed verdict says the table was offline for writes while the run held it")
	})

	t.Run("an error with the zero result is a failure", func(t *testing.T) {
		v, err := copySwapOutcome(st, holdSlot, schemachange.Result{}, releaseErr)
		assert.ErrorIs(t, err, releaseErr)
		assert.Equal(t, verdict.OutcomeFailed, v.Outcome)
	})
}

// The host's sizing, interval, and progress hook reach the Runner as given,
// and the route fixes ReplaceDone on. The Runner's hook is the route's own:
// it tolerates a host that set none, hands the host's the row as saved,
// and returns what the host's returned, so a host's error stops the run as
// the Runner's contract says.
func TestCopySwapRunOptionsCarryTheHostsPolicy(t *testing.T) {
	logger := slog.New(slog.DiscardHandler)
	row := checkpoint.Checkpoint{Schema: "billing", Table: "orders", Phase: checkpoint.PhaseVerifying}

	t.Run("passes sizing and choices through", func(t *testing.T) {
		got := CopySwapOptions{
			KeepOld:             true,
			Copier:              copier.Options{Workers: 3},
			CheckpointInterval:  2 * time.Second,
			SlotLagCeilingBytes: 3 << 30,
		}.runOptions(logger)
		assert.True(t, got.KeepOld)
		assert.True(t, got.ReplaceDone)
		assert.Equal(t, 3, got.Copier.Workers)
		assert.Equal(t, 2*time.Second, got.CheckpointInterval)
		assert.Same(t, logger, got.Catchup.Logger, "the catch-up's requeue warnings reach the call's diagnostics")
		assert.Equal(t, int64(3<<30), got.Catchup.SlotLagCeiling, "the ceiling reaches the catch-up that enforces it")
	})

	t.Run("an unset ceiling leaves the catch-up its default", func(t *testing.T) {
		got := CopySwapOptions{}.runOptions(logger)
		assert.Zero(t, got.Catchup.SlotLagCeiling, "zero is the catch-up's decode.DefaultSlotLagCeiling")
	})

	t.Run("a run without a hook saves without complaint", func(t *testing.T) {
		got := CopySwapOptions{}.runOptions(logger)
		require.NotNil(t, got.AfterCheckpoint)
		assert.NoError(t, got.AfterCheckpoint(t.Context(), row))
	})

	t.Run("the hook sees the row as saved and its error stops the run", func(t *testing.T) {
		hookErr := errors.New("host is draining")
		var seen checkpoint.Checkpoint
		got := CopySwapOptions{OnCheckpoint: func(_ context.Context, cp checkpoint.Checkpoint) error {
			seen = cp
			return hookErr
		}}.runOptions(logger)
		assert.ErrorIs(t, got.AfterCheckpoint(t.Context(), row), hookErr)
		assert.Equal(t, row, seen)
	})
}

// The preflight's disk check counts the ceiling the catch-up will enforce:
// the host's when it set one, decode.DefaultSlotLagCeiling when it left it
// zero, so an unset ceiling is not counted as no WAL at all.
func TestCopySwapEnvironmentCountsTheEffectiveSlotLagCeiling(t *testing.T) {
	t.Run("a set ceiling is counted as given", func(t *testing.T) {
		got := CopySwapOptions{FreeDiskBytes: 8 << 30, SlotLagCeilingBytes: 3 << 30}.environment()
		assert.True(t, got.LogicalDecoding)
		assert.Equal(t, int64(8<<30), got.FreeDiskBytes)
		assert.Equal(t, int64(3<<30), got.SlotLagCeilingBytes)
	})

	t.Run("an unset ceiling is counted as the default", func(t *testing.T) {
		got := CopySwapOptions{FreeDiskBytes: 8 << 30}.environment()
		assert.Equal(t, decode.DefaultSlotLagCeiling, got.SlotLagCeilingBytes)
	})
}

// The detail names what the run proved; the kept-old wording and the
// dropped wording are never both present, and the quiesced wording appears
// exactly when the run fenced the source's writes, since the outcome's
// exit code otherwise reads as online-safe.
func TestCopySwapDetail(t *testing.T) {
	dropped := copySwapDetail(schemachange.Result{
		Verification:    checksum.Report{Rows: 2500, Chunks: 3},
		OldTableDropped: true,
	}, false)
	assert.Equal(t, "verified 2500 rows in 3 chunks; the retained source is dropped", dropped)

	// A kept retained source is named as the swap's proof names it, quoted
	// and schema-qualified, beside the statement that ends the rollback
	// window, so the operator need not search the catalog for it.
	kept := copySwapDetail(schemachange.Result{
		Verification: checksum.Report{Rows: 10, Chunks: 1, Settled: 1},
		Swapped:      schemachange.SwapProof{Schema: "public", Table: "orders", OldTable: schemachange.OldName("public", "orders")},
		Reconciled:   true,
	}, false)
	assert.Equal(t, "verified 10 rows in 1 chunks (1 settled against the stream); "+
		`the retained source is kept as "public"."_pgsprite_c74da4a21f58f903_old"; `+
		`DROP TABLE "public"."_pgsprite_c74da4a21f58f903_old" removes it with its indexes once it is no longer needed, `+
		"and a later copy-and-swap of this table is refused until then; "+
		"the run reconciled a lost replication slot before catching up", kept)

	// A swap that compared the keys its live pass left names how many and
	// how long the compare ran under the lock, so a host reading the
	// verdict sees what the swap paid without --debug.
	carried := copySwapDetail(schemachange.Result{
		Verification:    checksum.Report{Rows: 300, Chunks: 1},
		CarriedCompare:  schemachange.CarriedCompare{Keys: 7, Elapsed: 12 * time.Millisecond},
		OldTableDropped: true,
	}, false)
	assert.Equal(t, "verified 300 rows in 1 chunks; compared 7 still-changing keys under the swap lock in 12ms; "+
		"the retained source is dropped", carried)

	quiesced := copySwapDetail(schemachange.Result{
		Verification:    checksum.Report{Rows: 4, Chunks: 1},
		OldTableDropped: true,
	}, true)
	assert.Equal(t, "verified 4 rows in 1 chunks; the retained source is dropped; "+
		"writes to the table were blocked for the length of the run", quiesced)

	// A run that only finished a swap an earlier run committed says so,
	// rather than reading as a pass over an empty table.
	finished := copySwapDetail(schemachange.Result{
		FinishedEarlierSwap: true,
		OldTableDropped:     true,
	}, false)
	assert.Equal(t, "finished the swap an earlier run committed; nothing was copied or verified by this run; "+
		"the retained source is dropped", finished)
}

// The verification pass's figures reach automation as the verdict's
// verification object, not only as the detail's prose: a live pass that
// settled one chunk against the stream and left three keys of two unsettled
// chunks for the swap serialises those exact counts, the key count and
// never the keys, while the detail stays the prose it always was.
func TestCopySwapVerdictCarriesTheVerificationFigures(t *testing.T) {
	st := parseCopySwapStatement(t)
	done := schemachange.Result{
		Checkpoint:      checkpoint.Checkpoint{Phase: checkpoint.PhaseDone},
		Verification:    checksum.Report{Rows: 52693, Chunks: 26, Settled: 1, Unsettled: 2, Carried: 3},
		OldTableDropped: true,
	}
	v, err := copySwapOutcome(st, holdSlot, done, nil)
	require.NoError(t, err)

	js, err := v.JSON()
	require.NoError(t, err)
	var decoded struct {
		Verification json.RawMessage `json:"verification"`
	}
	require.NoError(t, json.Unmarshal([]byte(js), &decoded))
	assert.JSONEq(t, `{"rows": 52693, "chunks": 26, "settled": 1, "unsettled": 2, "carried": 3}`,
		string(decoded.Verification))
	assert.Equal(t, "verified 52693 rows in 26 chunks (1 settled against the stream); "+
		"the retained source is dropped", v.Detail)
	assert.NotContains(t, js, "retained_table", "a dropped retained source leaves no name to report")
}

// A run that kept the retained source hands its name to automation as the
// verdict's retained_table, quoted and schema-qualified as DROP TABLE takes
// it, so an orchestrator can end the rollback window without parsing detail.
func TestCopySwapVerdictNamesTheKeptRetainedTable(t *testing.T) {
	st := parseCopySwapStatement(t)
	kept := schemachange.Result{
		Checkpoint:   checkpoint.Checkpoint{Phase: checkpoint.PhaseDone},
		Verification: checksum.Report{Rows: 4, Chunks: 1},
		Swapped:      schemachange.SwapProof{Schema: "public", Table: "orders", OldTable: schemachange.OldName("public", "orders")},
	}
	v, err := copySwapOutcome(st, holdSlot, kept, nil)
	require.NoError(t, err)

	js, err := v.JSON()
	require.NoError(t, err)
	var decoded struct {
		RetainedTable string `json:"retained_table"`
	}
	require.NoError(t, json.Unmarshal([]byte(js), &decoded))
	assert.Equal(t, `"public"."_pgsprite_c74da4a21f58f903_old"`, decoded.RetainedTable)
}

// A Result that keeps the retained source but carries no swap proof has no
// name to report, so the verdict names nothing rather than a DROP TABLE of
// two empty identifiers that cannot run.
func TestRetainedTableIsEmptyWhenTheResultCarriesNoSwapProof(t *testing.T) {
	st := parseCopySwapStatement(t)
	done := schemachange.Result{Checkpoint: checkpoint.Checkpoint{Phase: checkpoint.PhaseDone}}
	v, err := copySwapOutcome(st, holdSlot, done, nil)
	require.NoError(t, err)
	assert.Empty(t, v.RetainedTable)
	assert.Equal(t, "verified 0 rows in 0 chunks; the retained source is kept under its _old name", v.Detail)
}

// The ANALYZE a run made of its shadow rides the verdict as the same
// statistics_refresh object the native retype path reports. A statement
// that retyped no column still had its new table analyzed, and its JSON
// names an empty list of columns rather than null; a refresh that did not
// run names the ANALYZE of the table under the source's name, to be run as
// its owner; and a run that only finished an earlier run's swap, whose
// table has been analyzed, reports none.
func TestCopySwapVerdictCarriesTheShadowStatistics(t *testing.T) {
	done := checkpoint.Checkpoint{Phase: checkpoint.PhaseDone}
	shadow := schemachange.Proof{Schema: "billing", SourceTable: "Order Lines"}
	dropColumn, err := statement.ParseOne(`ALTER TABLE billing."Order Lines" DROP COLUMN note`)
	require.NoError(t, err)

	v, err := copySwapOutcome(dropColumn, holdSlot, schemachange.Result{
		Checkpoint: done, Shadow: shadow, Statistics: &schemachange.ShadowStatistics{Analyzed: true},
	}, nil)
	require.NoError(t, err)
	js, err := v.JSON()
	require.NoError(t, err)
	var decoded struct {
		StatisticsRefresh json.RawMessage `json:"statistics_refresh"`
	}
	require.NoError(t, json.Unmarshal([]byte(js), &decoded))
	assert.JSONEq(t, `{"columns": [], "refreshed": true}`, string(decoded.StatisticsRefresh))
	assert.Contains(t, v.Detail, "; the new table was analyzed before the swap")

	v, err = copySwapOutcome(parseCopySwapStatement(t), holdSlot, schemachange.Result{
		Checkpoint: done, Shadow: shadow,
		Statistics: &schemachange.ShadowStatistics{Err: errors.New("canceling statement due to lock timeout")},
	}, nil)
	require.NoError(t, err)
	assert.Equal(t, &verdict.StatisticsRefresh{Columns: []string{"id"}, Pending: `ANALYZE "billing"."Order Lines"`},
		v.StatisticsRefresh)
	assert.Contains(t, v.Detail, `; the new table was not analyzed before the swap and has no planner statistics: run ANALYZE "billing"."Order Lines" as the table's owner`)

	v, err = copySwapOutcome(parseCopySwapStatement(t), holdSlot, schemachange.Result{
		Checkpoint: done, Shadow: shadow, FinishedEarlierSwap: true,
	}, nil)
	require.NoError(t, err)
	assert.Nil(t, v.StatisticsRefresh)
}
