package schemachange_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/checkpoint"
	"github.com/block/pg-sprite/pkg/schemachange"
)

// WriteFenceStands follows the fence a stopped quiesced run left through
// each state an operator can put it in, read without the table's lock: it
// reports the fence while it refuses an application's writes — enabled
// ALWAYS as the run left it, or for origin sessions — and not once it is
// enabled for replica sessions only, disabled, or dropped, nor for a name
// no relation bears.
func TestWriteFenceStandsFollowsTheFencesState(t *testing.T) {
	f := newRunnerFixture(t)
	f.createOrders(t)
	stop := &stopAfter{phase: checkpoint.PhaseCopying}
	_, err := f.run(t, "orders", `ALTER TABLE %s.orders DROP COLUMN note`, schemachange.RunOptions{AfterCheckpoint: stop.hook})
	require.ErrorIs(t, err, errStopHere)

	stands := func() bool {
		t.Helper()
		fenced, err := schemachange.WriteFenceStands(t.Context(), f.pool, f.schema, "orders")
		require.NoError(t, err)
		return fenced
	}
	assert.True(t, stands(), "the stopped run left its fence enabled ALWAYS")

	f.exec(t, `ALTER TABLE %s.orders ENABLE TRIGGER pgsprite_write_fence`)
	assert.True(t, stands(), "a fence enabled for origin sessions still refuses an application's writes")

	f.exec(t, `ALTER TABLE %s.orders ENABLE REPLICA TRIGGER pgsprite_write_fence`)
	assert.False(t, stands(), "a fence enabled for replica sessions only lets an application's writes through")

	f.exec(t, `ALTER TABLE %s.orders DISABLE TRIGGER pgsprite_write_fence`)
	assert.False(t, stands(), "a disabled fence refuses no write")

	f.exec(t, `DROP TRIGGER pgsprite_write_fence ON %s.orders`)
	assert.False(t, stands(), "a dropped fence refuses no write")

	fenced, err := schemachange.WriteFenceStands(t.Context(), f.pool, f.schema, "no_such_table")
	require.NoError(t, err, "a name no relation bears is not an error")
	assert.False(t, fenced)
}
