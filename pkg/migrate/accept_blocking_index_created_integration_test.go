package migrate

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/statement"
	"github.com/block/pg-sprite/pkg/verdict"
)

// An index another session creates between the gate's catalog read and the
// accepted run's own read is dropped by the run, and the executed verdict
// carries no index-not-found cause: the cause described the gate's read,
// not the index the run dropped.
func TestAcceptBlockingDropsAnIndexCreatedAfterTheGateWithoutTheMissingCause(t *testing.T) {
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: testutil.StartPostgres(t)})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	schema := testutil.NewSchema(t, pool)
	_, err = pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %s.orders (
			id bigint PRIMARY KEY,
			total numeric
		)`, schema))
	require.NoError(t, err)
	st, err := statement.ParseOne(fmt.Sprintf("DROP INDEX %s.orders_total_idx", schema))
	require.NoError(t, err)

	gated, refused, err := GateWithCatalog(t.Context(), pool, st)
	require.NoError(t, err)
	require.True(t, refused)
	require.Equal(t, verdict.CauseIndexNotFound, gated.Cause)
	_, err = pool.Exec(t.Context(), fmt.Sprintf(`CREATE INDEX orders_total_idx ON %s.orders (total)`, schema))
	require.NoError(t, err)
	proof, err := gated.Refusal()
	require.NoError(t, err)
	opts := DefaultOptions()
	opts.AcceptBlocking = schema + ".orders"
	opts.AllowDestructive = schema + ".orders"

	v, err := acceptBlocking(t.Context(), pool, st, gated, proof, opts, 1)

	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeExecutedWithoutOnlineSafety, v.Outcome)
	assert.Empty(t, v.Cause, "an index that was found and dropped is not index-not-found")
	var exists bool
	require.NoError(t, pool.QueryRow(t.Context(),
		`SELECT pg_catalog.to_regclass($1) IS NOT NULL`, schema+".orders_total_idx").Scan(&exists))
	assert.False(t, exists, "the run dropped the index")
}
