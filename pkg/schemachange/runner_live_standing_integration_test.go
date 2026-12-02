package schemachange_test

import (
	"errors"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/checkpoint"
	"github.com/block/pg-sprite/pkg/schemachange"
	"github.com/block/pg-sprite/pkg/statement"
)

// The tests here stop a live run, change something it depends on by hand,
// and run the same statement again. The resume is refused, and the refusal
// carries a *StandingRunError naming what the stopped run leaves: its
// shadow, its replication slot, which retains WAL for as long as it
// stands, and its checkpoint row.

// assertLeavesLiveRun checks that err names the stopped live run row
// records as standing: the shadow, the slot and publication, and the row's
// phase.
func assertLeavesLiveRun(t *testing.T, err error, row checkpoint.Checkpoint) {
	t.Helper()
	standing, ok := errors.AsType[*schemachange.StandingRunError](err)
	require.True(t, ok, "the refusal names what the stopped run leaves: %v", err)
	assert.Equal(t, schemachange.StandingRunError{
		Schema:      row.Schema,
		Table:       row.Table,
		Shadow:      row.ShadowTable,
		Hold:        schemachange.HoldReplicationSlot,
		Slot:        row.SlotName,
		Publication: row.PublicationName,
		Phase:       row.Phase,
	}, *standing)
}

// A live run of
//
//	ALTER TABLE t ALTER COLUMN amount TYPE numeric(14,2) USING in_cents(amount)
//
// where in_cents is a function in the table's schema, stopped at its
// verifying save. Someone then replaces the function's body by hand:
//
//	CREATE OR REPLACE FUNCTION in_cents(amount numeric) RETURNS numeric
//		LANGUAGE sql IMMUTABLE
//		AS 'SELECT amount * 1000'
//
// The shadow holds amounts converted by the old body, so the rerun is
// refused as copy-conversion-drift before anything is written, and the
// refusal names the shadow, the slot, and the row the stopped run leaves.
// Putting the body back makes the catalog the build saw again, and the
// same rerun completes.
func TestRunnerLiveResumeOverConversionDriftNamesWhatTheRunLeaves(t *testing.T) {
	f := newDecodingFixture(t, 2500)
	inCents := func(factor string) {
		t.Helper()
		_, err := f.pool.Exec(t.Context(), `
			CREATE OR REPLACE FUNCTION `+pgx.Identifier{f.table.Schema}.Sanitize()+`.in_cents(amount numeric) RETURNS numeric
				LANGUAGE sql IMMUTABLE
				AS 'SELECT amount * `+factor+`'`)
		require.NoError(t, err)
	}
	inCents("100")
	st, err := statement.ParseOne(fmt.Sprintf(`
		ALTER TABLE %s
			ALTER COLUMN amount TYPE numeric(14,2) USING in_cents(amount)`, f.table.Qualified()))
	require.NoError(t, err)
	run := func(opts schemachange.RunOptions) (schemachange.Result, error) {
		t.Helper()
		r, err := schemachange.NewRunner(f.cfg, f.store, liveRunOptions(opts))
		require.NoError(t, err)
		return r.Run(t.Context(), f.pool, f.target, st)
	}
	_, err = run(schemachange.RunOptions{AfterCheckpoint: (&stopAfter{phase: checkpoint.PhaseVerifying}).hook})
	require.ErrorIs(t, err, errStopHere)
	row := f.inspectLiveRow(t)
	inCents("1000")

	_, err = run(schemachange.RunOptions{})
	require.Error(t, err)
	assert.Equal(t, schemachange.CauseCopyConversionDrift, schemachange.RefusalCauseOf(err))
	assertLeavesLiveRun(t, err, row)
	assert.Equal(t, row, f.inspectLiveRow(t), "the refused resume wrote nothing")

	inCents("100")
	result, err := run(schemachange.RunOptions{})
	require.NoError(t, err)
	assert.Equal(t, checkpoint.PhaseDone, result.Checkpoint.Phase)
}

// A live run of the fixture's widening, stopped at its verifying save.
// Someone then adds a column to its shadow by hand:
//
//	ALTER TABLE <shadow> ADD COLUMN stray text
//
// The source is as the run left it, so the row no longer describes the
// shadow under its name, and the rerun is refused as resume-row-mismatch
// with nothing written. The shadow under the derived name is still the one
// the row names, so the refusal names it, the slot, and the row as what
// the stopped run leaves, and the restart that drops them carries the
// change to done.
func TestRunnerLiveResumeOverAChangedShadowNamesWhatTheRunLeaves(t *testing.T) {
	f := newDecodingFixture(t, 2500)
	_, err := f.runLive(t, schemachange.RunOptions{AfterCheckpoint: (&stopAfter{phase: checkpoint.PhaseVerifying}).hook})
	require.ErrorIs(t, err, errStopHere)
	row := f.inspectLiveRow(t)
	_, err = f.pool.Exec(t.Context(), `
		ALTER TABLE `+pgx.Identifier{f.table.Schema, row.ShadowTable}.Sanitize()+`
			ADD COLUMN stray text`)
	require.NoError(t, err)

	_, err = f.runLive(t, schemachange.RunOptions{})
	require.Error(t, err)
	assert.Equal(t, schemachange.CauseResumeRowMismatch, schemachange.RefusalCauseOf(err))
	assertLeavesLiveRun(t, err, row)
	assert.Equal(t, row, f.inspectLiveRow(t), "the refused resume wrote nothing")

	result, err := f.runLive(t, schemachange.RunOptions{Restart: true})
	require.NoError(t, err)
	f.assertLiveDone(t, result)
}

// A live run of the fixture's widening, stopped at its verifying save,
// whose slot another backend then streams from, as a walsender of the
// stopped run's process does until it notices its client is gone. The
// rerun is refused as resume-slot-held with nothing written, and the
// refusal names the shadow, the slot, and the row the stopped run leaves.
// The holder is what stops it, not the run, so once the holder lets go the
// same rerun resumes from the row and completes.
func TestRunnerLiveResumeWhileAnotherBackendHoldsTheSlotNamesWhatTheRunLeaves(t *testing.T) {
	f := newDecodingFixture(t, 2500)
	_, err := f.runLive(t, schemachange.RunOptions{AfterCheckpoint: (&stopAfter{phase: checkpoint.PhaseVerifying}).hook})
	require.ErrorIs(t, err, errStopHere)
	row := f.inspectLiveRow(t)
	release := f.holdSlot(t, row.SlotName, row.LastAppliedLSN)

	_, err = f.runLive(t, schemachange.RunOptions{})
	require.Error(t, err)
	assert.Equal(t, schemachange.CauseResumeSlotHeld, schemachange.RefusalCauseOf(err))
	assertLeavesLiveRun(t, err, row)
	assert.Equal(t, row, f.inspectLiveRow(t), "the refused resume wrote nothing")

	release()
	f.awaitSlotReleased(t, row.SlotName)
	result, err := f.runLive(t, schemachange.RunOptions{})
	require.NoError(t, err)
	f.assertLiveDone(t, result)
}

// inspectLiveRow reads the fixture table's checkpoint row, which a stopped
// live run left naming its shadow, slot, and publication.
func (f reconcileFixture) inspectLiveRow(t *testing.T) checkpoint.Checkpoint {
	t.Helper()
	row, err := f.store.Inspect(t.Context(), f.table.Schema, f.table.Table)
	require.NoError(t, err)
	require.Equal(t, f.target.DecodingName(), row.SlotName)
	require.Equal(t, f.target.DecodingName(), row.PublicationName)
	return row
}
