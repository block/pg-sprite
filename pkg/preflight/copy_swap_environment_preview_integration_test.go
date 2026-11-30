package preflight_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/preflight"
)

// The environment preview runs without the shape proof, so it must read
// nothing a proof would guard: here another session holds ACCESS EXCLUSIVE
// on the table for the whole call, and the preview still answers, since it
// reads settings and the replication views only. On a server at wal_level
// = replica with one WAL sender and a physical slot already carrying the
// table's derived name, it reports all three shortfalls a live run would
// meet, in the environment check's order; the slot it names is the one the
// shape proof derives for the same table. A run that blocks the table's
// writes decodes no WAL and is told of none.
func TestPreviewCopySwapEnvironmentReadsNoRelation(t *testing.T) {
	serverURL := testutil.StartPostgresWithSettings(t, "wal_level=replica", "max_wal_senders=1")
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: serverURL})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	schema := testutil.NewSchema(t, pool)
	_, err = pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %s.ledger (
			id   bigint PRIMARY KEY,
			note text
		)`, schema))
	require.NoError(t, err)

	var database string
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT current_database()`).Scan(&database))
	slot := preflight.CopySwapDecodingName(database, schema, "ledger")
	_, err = pool.Exec(t.Context(), `SELECT pg_create_physical_replication_slot($1)`, slot)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := pool.Exec(context.WithoutCancel(t.Context()), `SELECT pg_drop_replication_slot($1)`, slot)
		assert.NoError(t, err)
	})

	holder, err := pool.Begin(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, holder.Rollback(context.WithoutCancel(t.Context()))) })
	_, err = holder.Exec(t.Context(), `LOCK TABLE `+pgx.Identifier{schema, "ledger"}.Sanitize()+` IN ACCESS EXCLUSIVE MODE`)
	require.NoError(t, err)

	advisories, err := preflight.PreviewCopySwapEnvironment(t.Context(), pool, schema, "ledger", true)
	require.NoError(t, err, "the preview waits on no lock the holder has")
	require.Len(t, advisories, 3)
	assert.Equal(t, preflight.CopySwapCauseLogicalDecodingUnavailable, advisories[0].Cause)
	assert.Equal(t, preflight.CopySwapSettingWALLevel, advisories[0].Setting)
	assert.Equal(t, preflight.CopySwapCauseSlotCollision, advisories[1].Cause)
	assert.Contains(t, advisories[1].Detail, slot)
	assert.Equal(t, preflight.CopySwapCauseSlotHeadroom, advisories[2].Cause)
	assert.Equal(t, preflight.CopySwapSettingMaxWALSenders, advisories[2].Setting)

	advisories, err = preflight.PreviewCopySwapEnvironment(t.Context(), pool, schema, "ledger", false)
	require.NoError(t, err)
	assert.Empty(t, advisories, "a run that blocks writes needs no logical decoding")
}
