package preflight_test

import (
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/preflight"
)

// The fold admits an admitted table on a sufficient cluster and mints the
// same target the three checks mint by hand, carrying the run mode it was
// verified for.
func TestCheckCopySwapMintsTheTargetTheThreeChecksMint(t *testing.T) {
	f := newCopySwapEnvironmentFixture(t, testutil.StartPostgresWithSettings(t, "wal_level=logical"))
	env := preflight.CopySwapEnvironment{LogicalDecoding: true, FreeDiskBytes: testutil.UnlimitedDisk}

	target, err := preflight.CheckCopySwap(t.Context(), f.pool, f.schema, "ledger", env)
	require.NoError(t, err)
	byHand, err := preflight.CheckCopySwapEnvironment(t.Context(), f.pool, f.shape, env)
	require.NoError(t, err)
	assert.Equal(t, byHand, target)
	assert.True(t, target.DecodesWAL())
	assert.Equal(t, "ledger", target.Table())
	assert.Equal(t, preflight.PKBigint, target.PKType())
}

// Each check refuses in its own vocabulary, so a caller of the fold still
// sees which of privileges, shape, or environment turned the run away: an
// engine role with no access is a privilege refusal, a composite key is a
// shape refusal, and an unmeasured volume is an environment refusal.
func TestCheckCopySwapReportsEachCheckInItsOwnVocabulary(t *testing.T) {
	sufficient := preflight.CopySwapEnvironment{FreeDiskBytes: testutil.UnlimitedDisk}

	t.Run("privileges", func(t *testing.T) {
		f := newPrivilegeFixture(t)
		_, err := preflight.CheckCopySwap(t.Context(), f.engine, f.schema, "target", sufficient)
		var privErr *preflight.PrivilegeError
		require.ErrorAs(t, err, &privErr)
	})

	t.Run("shape", func(t *testing.T) {
		pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: testutil.StartPostgres(t)})
		require.NoError(t, err)
		t.Cleanup(pool.Close)
		schema := testutil.NewSchema(t, pool)
		_, err = pool.Exec(t.Context(), fmt.Sprintf(`
			CREATE TABLE %s.pairs (
				left_id bigint,
				right_id bigint,
				PRIMARY KEY (left_id, right_id)
			)`, schema))
		require.NoError(t, err)

		_, err = preflight.CheckCopySwap(t.Context(), pool, schema, "pairs", sufficient)
		requireCopySwapCause(t, err, preflight.CopySwapCausePKUnsupported)
	})

	t.Run("environment", func(t *testing.T) {
		f := newCopySwapEnvironmentFixture(t, testutil.StartPostgres(t))
		_, err := preflight.CheckCopySwap(t.Context(), f.pool, f.schema, "ledger", preflight.CopySwapEnvironment{FreeDiskBytes: 0})
		requireCopySwapEnvironmentCause(t, err, preflight.CopySwapCauseDiskHeadroom, "")
	})
}

// The fold asks for replication access only when the run decodes WAL: an
// engine role holding the copy-and-swap tier without REPLICATION is
// admitted for a quiesced run, and the same role is refused a decoding run
// as a privilege refusal naming the grant, before any shape or cluster
// read.
func TestCheckCopySwapAsksForReplicationOnlyWhenTheRunDecodesWAL(t *testing.T) {
	f := newPrivilegeFixture(t)
	f.grant(t, fmt.Sprintf("GRANT USAGE, CREATE ON SCHEMA %s TO %s",
		f.schema, pgx.Identifier{f.owner}.Sanitize()))
	f.grant(t, fmt.Sprintf("GRANT %s TO %s",
		pgx.Identifier{f.owner}.Sanitize(), pgx.Identifier{f.role}.Sanitize()))

	quiesced, err := preflight.CheckCopySwap(t.Context(), f.engine, f.schema, "target",
		preflight.CopySwapEnvironment{FreeDiskBytes: testutil.UnlimitedDisk})
	require.NoError(t, err)
	assert.False(t, quiesced.DecodesWAL())
	assert.Equal(t, "target", quiesced.Table())

	_, err = preflight.CheckCopySwap(t.Context(), f.engine, f.schema, "target",
		preflight.CopySwapEnvironment{LogicalDecoding: true, FreeDiskBytes: testutil.UnlimitedDisk})
	var privErr *preflight.PrivilegeError
	require.ErrorAs(t, err, &privErr)
	assert.Equal(t, fmt.Sprintf("ALTER ROLE %s WITH REPLICATION",
		pgx.Identifier{f.role}.Sanitize()), privErr.Grant)
}

// The shadow is built as the table's owner, so the owner's own USAGE and
// CREATE on the schema are what the build needs; an engine role that holds
// them directly does not lend them to the owner. With the engine role
// holding both and the owner neither, the ladder and the shape pass — a
// discard, which proves only those two and creates nothing, is admitted —
// but the fold refuses the run, naming the owner and granting exactly what
// it lacks: both privileges first, then USAGE alone once CREATE is granted.
// With both granted the target is minted.
func TestCheckCopySwapRefusesAnOwnerWithoutSchemaAccess(t *testing.T) {
	f := newPrivilegeFixture(t)
	f.grant(t, fmt.Sprintf("GRANT USAGE, CREATE ON SCHEMA %s TO %s",
		f.schema, pgx.Identifier{f.role}.Sanitize()))
	f.grant(t, fmt.Sprintf("GRANT %s TO %s",
		pgx.Identifier{f.owner}.Sanitize(), pgx.Identifier{f.role}.Sanitize()))
	quiesced := preflight.CopySwapEnvironment{FreeDiskBytes: testutil.UnlimitedDisk}

	role, err := preflight.CheckPrivileges(t.Context(), f.engine, f.schema, "target",
		preflight.Requirement{Tier: preflight.TierCopyAndSwap})
	require.NoError(t, err, "the ladder checks the engine role, which holds the schema access")
	_, err = preflight.CheckCopySwapShape(t.Context(), f.engine, f.schema, "target", role)
	require.NoError(t, err, "the discard's proof does not ask the owner for schema access")

	_, err = preflight.CheckCopySwap(t.Context(), f.engine, f.schema, "target", quiesced)
	var privErr *preflight.PrivilegeError
	require.ErrorAs(t, err, &privErr)
	assert.Equal(t, preflight.TierCopyAndSwap, privErr.Tier)
	assert.Equal(t, f.owner, privErr.Owner)
	assert.Equal(t, fmt.Sprintf("GRANT USAGE, CREATE ON SCHEMA %s TO %s",
		pgx.Identifier{f.schema}.Sanitize(), pgx.Identifier{f.owner}.Sanitize()), privErr.Grant)

	f.grant(t, fmt.Sprintf("GRANT CREATE ON SCHEMA %s TO %s",
		f.schema, pgx.Identifier{f.owner}.Sanitize()))
	_, err = preflight.CheckCopySwap(t.Context(), f.engine, f.schema, "target", quiesced)
	require.ErrorAs(t, err, &privErr)
	assert.Equal(t, f.owner, privErr.Owner)
	assert.Equal(t, fmt.Sprintf("GRANT USAGE ON SCHEMA %s TO %s",
		pgx.Identifier{f.schema}.Sanitize(), pgx.Identifier{f.owner}.Sanitize()), privErr.Grant)

	f.grant(t, privErr.Grant)
	target, err := preflight.CheckCopySwap(t.Context(), f.engine, f.schema, "target", quiesced)
	require.NoError(t, err)
	assert.Equal(t, f.owner, target.OwnerRole())
}
