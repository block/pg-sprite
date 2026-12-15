package cli

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/migrate"
	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/verdict"
)

// The run checks a schema-qualified statement's copy-and-swap
// acknowledgements before it reads the table, so
//
//	ALTER TABLE <schema>.missing ADD COLUMN note text
//
// with --block-writes naming another table fails on the mismatch even
// though the table does not exist, and the dry run fails the same way
// rather than reporting the missing table.
func TestMigrateDryRunChecksTheBlockWritesAckBeforeAMissingTable(t *testing.T) {
	url := testutil.StartPostgres(t)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	schema := testutil.NewSchema(t, pool)
	alter := fmt.Sprintf(`
		ALTER TABLE %s.missing
			ADD COLUMN note text`, schema)
	withAck := func(cmd *MigrateCmd) *MigrateCmd {
		cmd.BlockWrites = schema + ".other"
		return cmd
	}

	var runOut strings.Builder
	require.ErrorIs(t, withAck(newMigrateCmd(url, alter)).run(t.Context(), &runOut), migrate.ErrBlockWritesMismatch)
	assert.Empty(t, runOut.String(), "a rejected acknowledgement reports no verdict")

	dry := withAck(newMigrateCmd(url, alter))
	dry.DryRun = true
	var dryOut strings.Builder
	require.ErrorIs(t, dry.run(t.Context(), &dryOut), migrate.ErrBlockWritesMismatch, "the dry run must fail where the run fails")
	assert.Empty(t, dryOut.String(), "a rejected acknowledgement plans nothing")
}

// The same holds for --restart: the run checks that it names the
// statement's table before it reads the table, so
//
//	ALTER TABLE <schema>.missing ADD COLUMN note text
//
// with --restart naming another table fails on the mismatch, and the dry
// run fails the same way rather than reporting the missing table.
func TestMigrateDryRunChecksTheRestartAckBeforeAMissingTable(t *testing.T) {
	url := testutil.StartPostgres(t)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	schema := testutil.NewSchema(t, pool)
	alter := fmt.Sprintf(`
		ALTER TABLE %s.missing
			ADD COLUMN note text`, schema)
	withAck := func(cmd *MigrateCmd) *MigrateCmd {
		cmd.Restart = schema + ".other"
		return cmd
	}

	var runOut strings.Builder
	require.ErrorIs(t, withAck(newMigrateCmd(url, alter)).run(t.Context(), &runOut), migrate.ErrRestartMismatch)
	assert.Empty(t, runOut.String(), "a rejected acknowledgement reports no verdict")

	dry := withAck(newMigrateCmd(url, alter))
	dry.DryRun = true
	var dryOut strings.Builder
	require.ErrorIs(t, dry.run(t.Context(), &dryOut), migrate.ErrRestartMismatch, "the dry run must fail where the run fails")
	assert.Empty(t, dryOut.String(), "a rejected acknowledgement plans nothing")
}

// A --restart that does name the missing table still needs a statement
// the copy-and-swap backend executes. The run reads no facts of a table
// that does not exist, so
//
//	ALTER TABLE <schema>.missing ADD COLUMN note text
//
// routes against none, to a backend other than copy-and-swap, and with no
// stopped run on the table to resume the run rejects the acknowledgement
// before it reports the missing table, with an error wrapping
// migrate.ErrRestartRouteMismatch. The dry run reaches the same check on
// the same zero facts and fails with the same sentinel, not with the
// table-not-found refusal.
func TestMigrateDryRunChecksTheRestartRouteOfAMissingTable(t *testing.T) {
	url := testutil.StartPostgres(t)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	schema := testutil.NewSchema(t, pool)
	alter := fmt.Sprintf(`
		ALTER TABLE %s.missing
			ADD COLUMN note text`, schema)
	withAck := func(cmd *MigrateCmd) *MigrateCmd {
		cmd.Restart = schema + ".missing"
		cmd.JSON = true
		return cmd
	}

	var runOut strings.Builder
	runErr := withAck(newMigrateCmd(url, alter)).run(t.Context(), &runOut)
	require.ErrorIs(t, runErr, migrate.ErrRestartRouteMismatch)
	assert.NotErrorIs(t, runErr, verdict.ErrRefused, "a rejected acknowledgement is not a refusal verdict")
	assert.NotErrorIs(t, runErr, preflight.ErrTableNotFound, "the acknowledgement is checked before the missing table")
	assert.NotErrorIs(t, runErr, migrate.ErrRestartMismatch, "the acknowledgement names the statement's table")
	assert.Empty(t, runOut.String(), "a rejected acknowledgement reports no verdict")

	dry := withAck(newMigrateCmd(url, alter))
	dry.DryRun = true
	var dryOut strings.Builder
	dryErr := dry.run(t.Context(), &dryOut)
	require.ErrorIs(t, dryErr, migrate.ErrRestartRouteMismatch, "the dry run must fail where the run fails: %s", dryOut.String())
	assert.NotErrorIs(t, dryErr, preflight.ErrTableNotFound, "the dry run checks the acknowledgement before the missing table too")
	assert.Empty(t, dryOut.String(), "a rejected acknowledgement plans nothing")
}
