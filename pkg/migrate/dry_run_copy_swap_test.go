package migrate

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/router"
	"github.com/block/pg-sprite/pkg/statement"
)

// Run hands an index rename to its own executor before it resolves a target
// table or compares a restart acknowledgement with one, and that executor
// refuses every restart acknowledgement as not applying to an index rename.
// The dry run's check therefore returns that error, not a mismatch with the
// table the acknowledgement names, and returns it before reading the
// database: the pool is nil.
func TestCheckCopySwapAcknowledgementsGivesAnIndexRenameItsOwnExecutorsError(t *testing.T) {
	st, err := statement.ParseOne(`ALTER INDEX app.a RENAME TO b`)
	require.NoError(t, err)
	opts := Options{}
	opts.CopySwap.Restart = "app.other"
	rs := router.Statement{Disposition: router.DispositionExecute, Backend: router.BackendNative}

	err = CheckCopySwapAcknowledgements(t.Context(), nil, st, "app", "a", rs, opts)

	require.ErrorIs(t, err, ErrIndexRenameAcknowledgement)
	var mismatch *AcknowledgementMismatchError
	assert.NotErrorAs(t, err, &mismatch, "an index rename never compares the acknowledgement with a table")
}

// A statement routed to copy-and-swap is checked against its resolved
// target: a restart acknowledgement naming another table is the mismatch
// error Run returns, decided before the database is read.
func TestCheckCopySwapAcknowledgementsRejectsARestartNamingAnotherTable(t *testing.T) {
	st, err := statement.ParseOne(`ALTER TABLE app.orders ALTER COLUMN id TYPE bigint`)
	require.NoError(t, err)
	opts := Options{}
	opts.CopySwap.Restart = "app.other"
	rs := router.Statement{Disposition: router.DispositionExecute, Backend: router.BackendCopyAndSwap}

	err = CheckCopySwapAcknowledgements(t.Context(), nil, st, "app", "orders", rs, opts)

	var mismatch *AcknowledgementMismatchError
	require.ErrorAs(t, err, &mismatch)
	assert.Equal(t, "restart", mismatch.Acknowledgement)
	assert.Equal(t, "app.orders", mismatch.Table)
}

// runsCopySwap decides whether the dry run reads the copy-and-swap route's
// preflight for a statement, so it must hand the route exactly the
// statements Run hands it: one the router sends to the copy-and-swap
// backend to execute, and one that resumes a stopped run however it routes,
// unless a force acknowledgement sends a fresh statement down the native
// attempt.
func TestRunsCopySwap(t *testing.T) {
	copySwap := router.Statement{Disposition: router.DispositionExecute, Backend: router.BackendCopyAndSwap}
	native := router.Statement{Disposition: router.DispositionExecute, Backend: router.BackendNative}
	refusedCopySwap := router.Statement{Disposition: router.DispositionRefuse, Backend: router.BackendCopyAndSwap}
	forced := Options{Force: "public.orders"}

	assert.True(t, runsCopySwap(copySwap, false, Options{}), "a statement routed to copy-and-swap takes the route")
	assert.False(t, runsCopySwap(native, false, Options{}), "a native statement does not")
	assert.False(t, runsCopySwap(refusedCopySwap, false, Options{}), "a statement the router refuses is not executed by any backend")
	assert.False(t, runsCopySwap(copySwap, false, forced), "a force acknowledgement sends a fresh statement down the native attempt")
	assert.True(t, runsCopySwap(native, true, Options{}), "a statement that resumes a stopped run takes the route however it routes")
	assert.True(t, runsCopySwap(native, true, forced), "a resume takes the route even under a force acknowledgement")
}
