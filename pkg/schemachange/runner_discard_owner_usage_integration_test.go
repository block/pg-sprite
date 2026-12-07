package schemachange_test

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/checkpoint"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/schemachange"
)

// stopOwnedRun stops a quiesced run of restartAlter on orders, which an
// ordinary role owns, in verifying, leaving its shadow, the write fence,
// and its row, and returns the fixture and the owner's role name.
func stopOwnedRun(t *testing.T) (runnerFixture, string) {
	t.Helper()
	sf, role := newShadowFixtureWithRole(t)
	store, err := checkpoint.NewStore(sf.pool, checkpoint.Options{})
	require.NoError(t, err)
	f := runnerFixture{shadowFixture: sf, store: store}
	f.createOrders(t)
	owner := pgx.Identifier{role}.Sanitize()
	f.exec(t, `GRANT USAGE, CREATE ON SCHEMA %s TO `+owner)
	f.exec(t, `ALTER TABLE %s.orders OWNER TO `+owner)
	f.exec(t, `ALTER STATISTICS %s.orders_qty_sku_stat OWNER TO `+owner)
	_, err = f.run(t, "orders", restartAlter, schemachange.RunOptions{AfterCheckpoint: (&stopAfter{phase: checkpoint.PhaseVerifying}).hook})
	require.ErrorIs(t, err, errStopHere)
	return f, role
}

// requireUsageRefusal checks that err is the privilege refusal of role,
// the shadow's owner, granting USAGE on schema alone.
func requireUsageRefusal(t *testing.T, err error, role, schema string) {
	t.Helper()
	privErr, ok := errors.AsType[*preflight.PrivilegeError](err)
	require.True(t, ok, "the owner's missing USAGE is a privilege refusal: %v", err)
	assert.Equal(t, preflight.TierCopyAndSwap, privErr.Tier)
	assert.Equal(t, role, privErr.Owner)
	assert.Equal(t, `GRANT USAGE ON SCHEMA `+pgx.Identifier{schema}.Sanitize()+` TO `+pgx.Identifier{role}.Sanitize(), privErr.Grant,
		"a discard creates nothing, so it asks for USAGE alone")
}

// A discard drops the shadow as the table's owner, and DROP TABLE names
// the shadow through its schema, which needs the owner's USAGE there. A
// quiesced run of
//
//	ALTER TABLE orders DROP COLUMN note
//
// on a table an ordinary role owns stops in verifying, leaving its shadow,
// the write fence, and its row; then the owner's USAGE on the schema is
// revoked:
//
//	REVOKE USAGE ON SCHEMA <schema> FROM <owner>
//
// The discard is refused before anything is dropped, with the privilege
// refusal naming the owner and granting USAGE alone, since a discard
// creates nothing; the shadow, the fence, and the row all stand. Once the
// owner holds USAGE through a role it is a member of, rather than
// directly, the discard drops all three.
func TestRunnerDiscardRefusesAnOwnerWithoutSchemaUsageBeforeDroppingAnything(t *testing.T) {
	f, role := stopOwnedRun(t)
	owner := pgx.Identifier{role}.Sanitize()
	shape := proveShape(t, f.pool, f.schema, "orders", false)
	stopped := leftoverState{Shadow: true, Fence: true, Row: true}
	require.Equal(t, stopped, readLeftovers(t, f.pool, shape))

	f.exec(t, `REVOKE USAGE ON SCHEMA %s FROM `+owner)
	discarded, err := discardWith(t, f.cfg, f.store, f.pool, shape)
	requireUsageRefusal(t, err, role, f.schema)
	assert.True(t, discarded.Nothing(), "the refusal came before anything was dropped")
	assert.Equal(t, stopped, readLeftovers(t, f.pool, shape), "the shadow, the fence, and the row all stand")
	assert.Equal(t, checkpoint.PhaseVerifying, f.inspectRow(t, "orders").Phase)

	group := pgx.Identifier{testutil.NewRole(t, f.pool, "NOLOGIN")}.Sanitize()
	t.Cleanup(func() {
		// The group role's grant on the schema would keep the role from
		// being dropped before the schema is.
		if _, err := f.pool.Exec(context.WithoutCancel(t.Context()), `REVOKE USAGE ON SCHEMA `+pgx.Identifier{f.schema}.Sanitize()+` FROM `+group); err != nil {
			t.Logf("revoke the group role's schema grant: %v", err)
		}
	})
	f.exec(t, `GRANT USAGE ON SCHEMA %s TO `+group)
	f.exec(t, `GRANT `+group+` TO `+owner)
	discarded, err = discardWith(t, f.cfg, f.store, f.pool, shape)
	require.NoError(t, err, "USAGE held through a role the owner is a member of reaches the owner")
	assert.Equal(t, schemachange.Discarded{
		Schema:     f.schema,
		Table:      "orders",
		RowPhase:   checkpoint.PhaseVerifying,
		Shadow:     schemachange.ShadowName(f.schema, "orders"),
		WriteFence: true,
	}, discarded)
	assert.Equal(t, leftoverState{}, readLeftovers(t, f.pool, shape))
}

// A shadow and a fence that no row records, as an operator who deleted the
// row leaves them, are discarded as leftovers, and the shadow is still
// dropped as the table's owner: with the owner's USAGE revoked the discard
// is refused before anything is dropped, and once the owner holds USAGE
// again it drops both.
func TestRunnerDiscardRefusesAnUnrecordedShadowWhoseOwnerLacksSchemaUsage(t *testing.T) {
	f, role := stopOwnedRun(t)
	owner := pgx.Identifier{role}.Sanitize()
	shape := proveShape(t, f.pool, f.schema, "orders", false)
	row, err := f.store.Inspect(t.Context(), f.schema, "orders")
	require.NoError(t, err)
	lock, err := dbconn.AcquireTableLock(t.Context(), f.cfg, f.schema, "orders")
	require.NoError(t, err)
	require.NoError(t, f.store.Delete(t.Context(), lock, f.schema, "orders", row.Identity()))
	require.NoError(t, lock.Release(t.Context()))
	unrecorded := leftoverState{Shadow: true, Fence: true}
	require.Equal(t, unrecorded, readLeftovers(t, f.pool, shape))

	f.exec(t, `REVOKE USAGE ON SCHEMA %s FROM `+owner)
	discarded, err := discardWith(t, f.cfg, f.store, f.pool, shape)
	requireUsageRefusal(t, err, role, f.schema)
	assert.True(t, discarded.Nothing(), "the refusal came before anything was dropped")
	assert.Equal(t, unrecorded, readLeftovers(t, f.pool, shape), "the shadow and the fence stand")

	f.exec(t, `GRANT USAGE ON SCHEMA %s TO `+owner)
	discarded, err = discardWith(t, f.cfg, f.store, f.pool, shape)
	require.NoError(t, err)
	assert.Equal(t, schemachange.Discarded{
		Schema:     f.schema,
		Table:      "orders",
		Shadow:     schemachange.ShadowName(f.schema, "orders"),
		WriteFence: true,
	}, discarded)
	assert.Equal(t, leftoverState{}, readLeftovers(t, f.pool, shape))
}

// A discard that finds no shadow drops nothing as the owner, so it does
// not ask the owner for USAGE: with the shadow dropped by hand and the
// owner's USAGE revoked, the discard still takes the fence off and deletes
// the row.
func TestRunnerDiscardWithNoShadowDoesNotAskTheOwnerForSchemaUsage(t *testing.T) {
	f, role := stopOwnedRun(t)
	owner := pgx.Identifier{role}.Sanitize()
	shape := proveShape(t, f.pool, f.schema, "orders", false)
	f.exec(t, `DROP TABLE %s.`+pgx.Identifier{schemachange.ShadowName(f.schema, "orders")}.Sanitize())
	require.Equal(t, leftoverState{Fence: true, Row: true}, readLeftovers(t, f.pool, shape))

	f.exec(t, `REVOKE USAGE ON SCHEMA %s FROM `+owner)
	discarded, err := discardWith(t, f.cfg, f.store, f.pool, shape)
	require.NoError(t, err, "no shadow, so nothing runs as the owner")
	assert.Equal(t, schemachange.Discarded{
		Schema:     f.schema,
		Table:      "orders",
		RowPhase:   checkpoint.PhaseVerifying,
		WriteFence: true,
	}, discarded)
	assert.Equal(t, leftoverState{}, readLeftovers(t, f.pool, shape))
}

// A run on a table since dropped leaves its shadow and its row; the
// discard drops the shadow as the owner its row records, so that role's
// missing USAGE on the schema is refused before anything is dropped, and
// once it holds USAGE again the discard drops the shadow and the row.
func TestRunnerDiscardGoneRefusesAShadowOwnerWithoutSchemaUsageBeforeDroppingAnything(t *testing.T) {
	f, role := stopOwnedRun(t)
	owner := pgx.Identifier{role}.Sanitize()
	f.exec(t, `DROP TABLE %s.orders CASCADE`)
	gone := proveGone(t, f.pool, f.schema, "orders", false)
	left := leftoverState{Shadow: true, Row: true}
	require.Equal(t, left, readLeftovers(t, f.pool, gone))

	f.exec(t, `REVOKE USAGE ON SCHEMA %s FROM `+owner)
	discarded, err := discardGoneWith(t, f.cfg, f.store, f.pool, gone)
	requireUsageRefusal(t, err, role, f.schema)
	assert.True(t, discarded.Nothing(), "the refusal came before anything was dropped")
	assert.Equal(t, left, readLeftovers(t, f.pool, gone), "the shadow and the row stand")

	f.exec(t, `GRANT USAGE ON SCHEMA %s TO `+owner)
	discarded, err = discardGoneWith(t, f.cfg, f.store, f.pool, gone)
	require.NoError(t, err)
	assert.Equal(t, schemachange.Discarded{
		Schema:   f.schema,
		Table:    "orders",
		RowPhase: checkpoint.PhaseVerifying,
		Shadow:   schemachange.ShadowName(f.schema, "orders"),
	}, discarded)
	assert.Equal(t, leftoverState{}, readLeftovers(t, f.pool, gone))
}
