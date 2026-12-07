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

// Every statement Run hands to its own executor before reading a table gets
// that executor's error for a restart or block-writes acknowledgement,
// decided before the database is read (the pool is nil). A partition create
// Run's gate refuses, and a CREATE TABLE that is no partition create, are
// not answered here: Run's gate refuses them first. Force on an index
// rename wins over restart, as it does in Run.
func TestCheckCopySwapAcknowledgementsGivesOwnExecutorStatementsTheirError(t *testing.T) {
	rs := router.Statement{Disposition: router.DispositionExecute, Backend: router.BackendNative}
	cases := map[string]struct {
		sql         string
		restart     string
		blockWrites string
		force       string
		want        error
		wantText    string
	}{
		"enum value add under restart":        {sql: `ALTER TYPE app.mood ADD VALUE 'ok'`, restart: "app.other", want: ErrEnumValueAcknowledgement},
		"enum value add under block-writes":   {sql: `ALTER TYPE app.mood ADD VALUE 'ok'`, blockWrites: "app.other", want: ErrEnumValueAcknowledgement},
		"enum type create under block-writes": {sql: `CREATE TYPE app.mood AS ENUM ('a')`, blockWrites: "app.t", want: ErrEnumValueAcknowledgement},
		"partition create under restart": {
			sql: `CREATE TABLE app.p1 PARTITION OF app.parent FOR VALUES FROM (1) TO (2)`, restart: "app.parent", want: ErrCreatePartitionAcknowledgement,
		},
		"index rename under force and restart": {
			sql: `ALTER INDEX app.a RENAME TO b`, force: "app.orders", restart: "app.orders", want: ErrIndexRenameAcknowledgement, wantText: "force names a table",
		},
		"index rename under block-writes": {
			sql: `ALTER INDEX app.a RENAME TO b`, blockWrites: "app.orders", want: ErrIndexRenameAcknowledgement, wantText: "block-writes names a table to fence",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			st, err := statement.ParseOne(tc.sql)
			require.NoError(t, err)
			opts := Options{Force: tc.force}
			opts.CopySwap.Restart = tc.restart
			opts.CopySwap.BlockWrites = tc.blockWrites

			err = CheckCopySwapAcknowledgements(t.Context(), nil, st, "app", "", rs, opts)

			require.ErrorIs(t, err, tc.want)
			assert.ErrorContains(t, err, tc.wantText)
			var mismatch *AcknowledgementMismatchError
			assert.NotErrorAs(t, err, &mismatch, "the statement never compares the acknowledgement with a table")
		})
	}

	t.Run("an unqualified partition create is left to Run's gate", func(t *testing.T) {
		st, err := statement.ParseOne(`CREATE TABLE p1 PARTITION OF app.parent FOR VALUES FROM (1) TO (2)`)
		require.NoError(t, err)
		_, refused := Gate(st)
		require.True(t, refused, "Run's gate refuses the statement before any acknowledgement check")
		opts := Options{}
		opts.CopySwap.Restart = "app.parent"

		assert.NoError(t, CheckCopySwapAcknowledgements(t.Context(), nil, st, "app", "", rs, opts))
	})

	t.Run("a copy-and-swap statement still gets the table check", func(t *testing.T) {
		st, err := statement.ParseOne(`ALTER TABLE app.orders ALTER COLUMN id TYPE bigint`)
		require.NoError(t, err)
		opts := Options{}
		opts.CopySwap.BlockWrites = "app.orders"
		swap := router.Statement{Disposition: router.DispositionExecute, Backend: router.BackendCopyAndSwap}

		assert.NoError(t, CheckCopySwapAcknowledgements(t.Context(), nil, st, "app", "orders", swap, opts),
			"block-writes naming the target passes the table check")
	})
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
