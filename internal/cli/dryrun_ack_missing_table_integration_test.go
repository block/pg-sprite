package cli

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/migrate"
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
	alter := "ALTER TABLE " + schema + ".missing ADD COLUMN note text"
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
