package migrate

import (
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/checkpoint"
	"github.com/block/pg-sprite/pkg/schemachange"
	"github.com/block/pg-sprite/pkg/statement"
	"github.com/block/pg-sprite/pkg/verdict"
)

// The tests here hold a stopped blocked-writes run's writes_blocked to the
// catalog: it is true only while the run's write fence stands on the
// table, whatever the checkpoint row says, so an operator told the table
// refuses writes finds it refusing them, and one told it takes writes
// finds it taking them.

// A run of
//
//	ALTER TABLE orders ALTER COLUMN qty TYPE bigint
//
// with writes blocked, stopped in verifying, leaves its row and its fence
// on the source. Another statement on the table,
//
//	ALTER TABLE orders DROP COLUMN note
//
// is refused copy-and-swap-run-stopped, and the fence still stands, so the
// verdict reports writes_blocked and a write to the table is refused with
// the fence's SQLSTATE.
func TestStoppedBlockWritesRunRefusalReportsTheFenceThatStands(t *testing.T) {
	f := newCopySwapFixture(t)
	f.createOrders(t)
	f.stopRetypeAtVerifying(t)

	v := f.runDropNoteOverStoppedRun(t)

	f.requireStoppedRunRefusal(t, v)
	assert.True(t, v.WritesBlocked, "the stopped run's fence stands on the source")
	f.requireInsertRefusedByFence(t)
}

// The same refusal after the fence was dropped by hand,
//
//	DROP TRIGGER pgsprite_write_fence ON orders
//
// leaves the row with no fence on the table: the verdict reports
// writes_blocked false, and a write to the table commits.
func TestStoppedBlockWritesRunRefusalReportsNoFenceOnceItIsDropped(t *testing.T) {
	f := newCopySwapFixture(t)
	f.createOrders(t)
	f.stopRetypeAtVerifying(t)
	f.exec(t, `DROP TRIGGER `+pgx.Identifier{schemachange.WriteFenceTrigger}.Sanitize()+` ON {schema}.orders`)

	v := f.runDropNoteOverStoppedRun(t)

	f.requireStoppedRunRefusal(t, v)
	assert.False(t, v.WritesBlocked, "no write fence stands on the source")
	f.exec(t, `INSERT INTO {schema}.orders (qty, note, sku) VALUES (1, 'unfenced', 'sku1')`)
}

// A fence left on the table but disabled,
//
//	ALTER TABLE orders DISABLE TRIGGER pgsprite_write_fence
//
// refuses no write, so the refusal reports writes_blocked false too, and
// a write to the table commits.
func TestStoppedBlockWritesRunRefusalReportsNoFenceOnceItIsDisabled(t *testing.T) {
	f := newCopySwapFixture(t)
	f.createOrders(t)
	f.stopRetypeAtVerifying(t)
	f.exec(t, `ALTER TABLE {schema}.orders DISABLE TRIGGER `+pgx.Identifier{schemachange.WriteFenceTrigger}.Sanitize())

	v := f.runDropNoteOverStoppedRun(t)

	f.requireStoppedRunRefusal(t, v)
	assert.False(t, v.WritesBlocked, "a disabled fence refuses no write")
	f.exec(t, `INSERT INTO {schema}.orders (qty, note, sku) VALUES (1, 'disabled', 'sku1')`)
}

// The stopped retype's table dropped with its fence and created again
// under the same name,
//
//	DROP TABLE orders CASCADE
//	CREATE TABLE orders (id bigserial PRIMARY KEY, qty integer NOT NULL, note text, sku text)
//
// leaves the row naming a relation that is gone. Running the stopped
// statement again is refused by the Runner, which finds the row does not
// match the new table, and nothing fences the new table: the verdict
// reports writes_blocked false, and a write to the table commits.
func TestBlockWritesResumeRefusedOverARecreatedTableReportsNoFence(t *testing.T) {
	f := newCopySwapFixture(t)
	f.createOrders(t)
	retype := f.stopRetypeAtVerifying(t)
	f.exec(t, `DROP TABLE {schema}.orders CASCADE`)
	f.exec(t, `
		CREATE TABLE {schema}.orders (
			id   bigserial PRIMARY KEY,
			qty  integer NOT NULL,
			note text,
			sku  text
		)`)

	v, err := Run(t.Context(), f.pool, retype, f.options())

	require.NoError(t, err, "a refusal is a verdict, not an error")
	assert.Equal(t, verdict.OutcomeRefused, v.Outcome, "%s: %s", v.Reason, v.Detail)
	assert.Equal(t, verdict.Cause(schemachange.CauseResumeRowMismatch), v.Cause, v.Detail)
	assert.Equal(t, checkpoint.PhaseVerifying, f.inspectRow(t).Phase, "the refusal leaves the row")
	assert.False(t, v.WritesBlocked, "the new table carries no write fence")
	f.exec(t, `INSERT INTO {schema}.orders (qty, note, sku) VALUES (1, 'recreated', 'sku1')`)
}

// The stopped retype's row deleted by hand,
//
//	DELETE FROM pgsprite.pgsprite_checkpoint
//	WHERE schema_name = '<schema>' AND table_name = 'orders'
//
// leaves its shadow and its fence with no row behind them. Running the
// retype again is refused shadow-unrecorded before it fences anything, and
// the fence it meets still refuses every application write, so the
// verdict reports writes_blocked even though no row records the fence.
func TestBlockWritesRefusalOverAnUnrecordedFenceReportsTheFence(t *testing.T) {
	f := newCopySwapFixture(t)
	f.createOrders(t)
	retype := f.stopRetypeAtVerifying(t)
	_, err := f.pool.Exec(t.Context(), `
		DELETE FROM pgsprite.pgsprite_checkpoint
		WHERE schema_name = $1
		  AND table_name = 'orders'`, f.schema)
	require.NoError(t, err)

	v, err := Run(t.Context(), f.pool, retype, f.options())

	require.NoError(t, err, "a refusal is a verdict, not an error")
	assert.Equal(t, verdict.OutcomeRefused, v.Outcome, "%s: %s", v.Reason, v.Detail)
	assert.Equal(t, verdict.Cause(schemachange.CauseShadowUnrecorded), v.Cause, v.Detail)
	assert.True(t, v.WritesBlocked, "the fence the deleted row recorded still stands")
	f.requireInsertRefusedByFence(t)
}

// runDropNoteOverStoppedRun runs
//
//	ALTER TABLE orders DROP COLUMN note
//
// through the front door, with the destructive acknowledgement, over the
// stopped retype of qty, and returns its verdict.
func (f copySwapFixture) runDropNoteOverStoppedRun(t *testing.T) verdict.Verdict {
	t.Helper()
	drop, err := statement.ParseOne(f.inSchema(`
		ALTER TABLE {schema}.orders
			DROP COLUMN note`))
	require.NoError(t, err)
	opts := f.options()
	opts.AllowDestructive = f.schema + ".orders"
	v, err := Run(t.Context(), f.pool, drop, opts)
	require.NoError(t, err, "a refusal is a verdict, not an error")
	return v
}

// requireInsertRefusedByFence checks that a write to orders is refused
// with the write fence's SQLSTATE.
func (f copySwapFixture) requireInsertRefusedByFence(t *testing.T) {
	t.Helper()
	_, err := f.pool.Exec(t.Context(), f.inSchema(`INSERT INTO {schema}.orders (qty, note, sku) VALUES (1, 'fenced', 'sku1')`))
	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr, "the fenced table refuses the write")
	assert.Equal(t, schemachange.WriteFenceSQLState, pgErr.Code)
}
