package schemachange_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/schemachange"
)

// A synchronous standby that goes away after the copy would leave the
// swap's commit waiting, with ACCESS EXCLUSIVE held on the source, until
// it returns, so every read of the table would queue behind the swap. The
// swap is refused before it requests its lock, with the source still live
// and the shadow kept for a later cutover once the standby is back (LK-2).
func TestCutoverRefusesWhileSynchronousStandbyMissing(t *testing.T) {
	cfg := dbconn.Config{URL: testutil.StartPostgresWithSettings(t)}
	pool, err := dbconn.NewPool(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	f := shadowFixture{cfg: cfg, pool: pool, schema: testutil.NewSchema(t, pool)}
	f.createOrders(t)
	s := f.stage(t, "orders", `ALTER TABLE %s.orders DROP COLUMN note`)
	testutil.SetSynchronousStandbyNames(t, pool, "ghost")

	_, err = f.cutover(t, s, schemachange.CutoverOptions{
		Options:      schemachange.Options{LockTimeout: time.Second},
		LockAttempts: 2,
		LockBackoff:  50 * time.Millisecond,
	})

	var missing *executor.SynchronousStandbyMissingError
	require.ErrorAs(t, err, &missing)
	assert.Equal(t, executor.SynchronousStandbyMissingError{StandbyNames: "ghost", Required: 1}, *missing)
	assert.Equal(t, executor.CodeSynchronousStandbyMissing, executor.OutcomeCode(err))
	assert.Equal(t, s.built.SourceOID(), f.relationOID(t, "orders"), "the source is still live")
	assert.True(t, f.relationExists(t, s.built.ShadowTable()), "the shadow is kept for a later cutover")
}
