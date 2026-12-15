package cli

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/checkpoint"
	"github.com/block/pg-sprite/pkg/router"
	"github.com/block/pg-sprite/pkg/schemachange"
	"github.com/block/pg-sprite/pkg/verdict"
)

// A copy-and-swap retype of orders stopped in verifying, so its shadow
// stands beside orders and its checkpoint row records the run. The shadow
// is the engine's, not a table a desired file declares: dropping it would
// leave the write fence on orders with no shadow to swap in. The dry run
// and the pinned run both refuse it with copy-and-swap-run-stopped (exit
// 2), the refusal the drop of orders itself gets, and the shadow stands.
func TestMigrateDropTableRefusesAStoppedRunsShadow(t *testing.T) {
	url, schema, pool := stoppedOrders(t)
	shadow := schemachange.ShadowName(schema, "orders")
	table := schema + "." + shadow

	p, code := previewDropTable(t, dropTableCommand(t, url, table))
	assert.Equal(t, 2, code)
	assert.Equal(t, verdict.ReasonCopyAndSwapRefused, p.Reason)
	assert.Equal(t, verdict.CauseCopyAndSwapRunStopped, p.Cause)
	assert.Equal(t, router.DispositionRefuse, p.Disposition)

	v, code, err := runDropTable(t, dropTableCommand(t, url, table,
		"--expect-fingerprint", p.Fingerprint, "--allow-destructive", table))
	require.ErrorIs(t, err, verdict.ErrRefused)
	assert.Equal(t, 2, code)
	assert.Equal(t, verdict.CauseCopyAndSwapRunStopped, v.Cause)
	assert.True(t, tableStands(t, pool, schema, shadow), "the stopped run's shadow must stand")
}

// The checkpoint table in the engine's pgsprite schema records every
// table's copy-and-swap run, here the run stopped on orders. pg-sprite
// never drops it: the dry run and the pinned run refuse it with
// unsupported-statement, class by-design (exit 2), and it stands.
func TestMigrateDropTableRefusesTheCheckpointTable(t *testing.T) {
	url, _, pool := stoppedOrders(t)
	table := checkpoint.SchemaName + "." + checkpoint.TableName

	p, code := previewDropTable(t, dropTableCommand(t, url, table))
	assert.Equal(t, 2, code)
	assert.Equal(t, verdict.ReasonUnsupportedStatement, p.Reason)
	assert.Equal(t, verdict.ClassByDesign, p.Class)

	v, code, err := runDropTable(t, dropTableCommand(t, url, table,
		"--expect-fingerprint", p.Fingerprint, "--allow-destructive", table))
	require.ErrorIs(t, err, verdict.ErrRefused)
	assert.Equal(t, 2, code)
	assert.Equal(t, verdict.ReasonUnsupportedStatement, v.Reason)
	assert.True(t, tableStands(t, pool, checkpoint.SchemaName, checkpoint.TableName), "the checkpoint table must stand")
}
