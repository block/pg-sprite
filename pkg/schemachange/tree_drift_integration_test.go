package schemachange

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
)

// builtTree creates a tree with ddl, builds and commits the shadow tree of
// the one rooted at root as the fixture's role, which owns the tree, and
// returns the tree's proof, as a run holds it between checkpoints.
func (f shadowTreeFixture) builtTree(t *testing.T, ddl, root string) shadowTree {
	t.Helper()
	f.exec(t, ddl)
	tx := f.begin(t)
	var owner string
	require.NoError(t, tx.QueryRow(t.Context(), `SELECT current_user`).Scan(&owner))
	tree, err := buildShadowTree(t.Context(), tx, anySizeTree(f.schema, root), owner)
	require.NoError(t, err)
	require.NoError(t, tx.Commit(t.Context()))
	return tree
}

// eventsByMonth is a tree partitioned by month on its key, the shape a
// scheduled job keeps adding the next month's partition to.
const eventsByMonth = `
	CREATE TABLE %[1]s.events (
		at date NOT NULL,
		note text,
		PRIMARY KEY (at)
	) PARTITION BY RANGE (at);
	CREATE TABLE %[1]s.events_2026_11 PARTITION OF %[1]s.events
		FOR VALUES FROM ('2026-11-01') TO ('2026-12-01');
	CREATE TABLE %[1]s.events_2026_12 PARTITION OF %[1]s.events
		FOR VALUES FROM ('2026-12-01') TO ('2027-01-01')`

// checkDrift runs the drift check in a transaction of its own.
func (f shadowTreeFixture) checkDrift(t *testing.T, tree shadowTree) error {
	t.Helper()
	return checkTreeDrift(t.Context(), f.begin(t), tree)
}

// treeDriftDetail requires err to be a partition-tree-drift refusal and
// returns its detail.
func treeDriftDetail(t *testing.T, err error) string {
	t.Helper()
	refusal, ok := errors.AsType[*RefusalError](err)
	require.True(t, ok, "a refusal: %v", err)
	assert.Equal(t, CausePartitionTreeDrift, refusal.Cause)
	return refusal.Detail
}

// Rows written to the tree are the stream's and the copy's business, not
// drift: a tree whose partitions are the ones the shadow tree pairs passes.
func TestTreeDriftCheckPassesATreeWhosePartitionsAreUnchanged(t *testing.T) {
	f := newShadowTreeFixture(t)
	tree := f.builtTree(t, ordersTree, "orders")
	f.exec(t, `INSERT INTO %s.orders (id, region) VALUES (5, 'us'), (150, 'eu'), (900, 'us')`)

	require.NoError(t, f.checkDrift(t, tree))
}

// A partition created under the tree during the run, such as the next
// month's partition a scheduled job adds, holds rows no copy reads, so the
// check refuses it, naming the partition, its parent, and its bound.
func TestTreeDriftCheckRefusesAPartitionCreatedDuringTheRun(t *testing.T) {
	f := newShadowTreeFixture(t)
	tree := f.builtTree(t, eventsByMonth, "events")
	f.exec(t, `
		CREATE TABLE %[1]s.events_2027_01 PARTITION OF %[1]s.events
			FOR VALUES FROM ('2027-01-01') TO ('2027-02-01')`)

	detail := treeDriftDetail(t, f.checkDrift(t, tree))
	s := f.schema
	assert.Equal(t, "the partition tree rooted at "+s+".events changed since its shadow tree was built: "+
		s+".events_2027_01 added under events as FOR VALUES FROM ('2027-01-01') TO ('2027-02-01'); "+
		"pause partition maintenance on the tree, then run the schema change again with --restart, which builds a new shadow tree", detail)
}

// A partition dropped during the run takes its rows out of the source
// without a change the stream could carry, so the check refuses it as gone.
func TestTreeDriftCheckRefusesAPartitionDroppedDuringTheRun(t *testing.T) {
	f := newShadowTreeFixture(t)
	tree := f.builtTree(t, ordersTree, "orders")
	f.exec(t, `DROP TABLE %s.orders_low`)

	detail := treeDriftDetail(t, f.checkDrift(t, tree))
	s := f.schema
	assert.Equal(t, "the partition tree rooted at "+s+".orders changed since its shadow tree was built: "+
		s+".orders_low gone; "+
		"pause partition maintenance on the tree, then run the schema change again with --restart, which builds a new shadow tree", detail)
}

// A DETACH PARTITION ... CONCURRENTLY started during the run and cancelled
// leaves the partition under its parent with its detach pending, but the
// tree no longer reads or writes its rows, and pg_partition_tree no longer
// lists it: the check refuses it as gone. The --restart the detail names
// then meets the preflight's copy-and-swap-partition-detach-pending, which
// names the FINALIZE that finishes it. The detach is cancelled by its
// statement timeout while a repeatable-read reader of the tree holds a
// snapshot it must wait out; a tree with a DEFAULT partition refuses a
// concurrent detach outright, so this tree has none.
func TestTreeDriftCheckRefusesAPartitionWithADetachPendingAsGone(t *testing.T) {
	f := newShadowTreeFixture(t)
	tree := f.builtTree(t, eventsByMonth, "events")
	reader, err := f.pool.BeginTx(t.Context(), pgx.TxOptions{IsoLevel: pgx.RepeatableRead})
	require.NoError(t, err)
	t.Cleanup(func() {
		// The test rolls the reader back itself once the detach is
		// cancelled; this one returns the connection if it stopped first.
		if err := reader.Rollback(context.WithoutCancel(t.Context())); !errors.Is(err, pgx.ErrTxClosed) {
			assert.NoError(t, err)
		}
	})
	_, err = reader.Exec(t.Context(), `SELECT count(*) FROM `+f.schema+`.events`)
	require.NoError(t, err)
	conn, err := f.pool.Acquire(t.Context())
	require.NoError(t, err)
	t.Cleanup(conn.Release)
	_, err = conn.Exec(t.Context(), `SET statement_timeout = '500ms'`)
	require.NoError(t, err)
	_, err = conn.Exec(t.Context(), `ALTER TABLE `+f.schema+`.events DETACH PARTITION `+f.schema+`.events_2026_11 CONCURRENTLY`)
	pgErr, ok := errors.AsType[*pgconn.PgError](err)
	require.True(t, ok, "the detach fails with a server error: %v", err)
	require.Equal(t, "57014", pgErr.Code, "the detach waits out the reader's snapshot and is cancelled")
	_, err = conn.Exec(t.Context(), `RESET statement_timeout`)
	require.NoError(t, err)
	conn.Release()
	require.NoError(t, reader.Rollback(t.Context()))

	detail := treeDriftDetail(t, f.checkDrift(t, tree))
	s := f.schema
	assert.Equal(t, "the partition tree rooted at "+s+".events changed since its shadow tree was built: "+
		s+".events_2026_11 gone; "+
		"pause partition maintenance on the tree, then run the schema change again with --restart, which builds a new shadow tree", detail)
}

// A partition detached and attached again under another bound is the same
// relation holding other rows than its shadow partition admits: partitions
// are matched by OID, so the check names it as changed, with both bounds,
// not as one gone and one added.
func TestTreeDriftCheckRefusesAPartitionReattachedUnderAnotherBound(t *testing.T) {
	f := newShadowTreeFixture(t)
	tree := f.builtTree(t, ordersTree, "orders")
	f.exec(t, `ALTER TABLE %[1]s.orders DETACH PARTITION %[1]s.orders_low`)
	f.exec(t, `
		ALTER TABLE %[1]s.orders ATTACH PARTITION %[1]s.orders_low
			FOR VALUES FROM (0) TO (50)`)

	detail := treeDriftDetail(t, f.checkDrift(t, tree))
	s := f.schema
	assert.Equal(t, "the partition tree rooted at "+s+".orders changed since its shadow tree was built: "+
		s+".orders_low now FOR VALUES FROM ('0') TO ('50'), was FOR VALUES FROM ('0') TO ('100'); "+
		"pause partition maintenance on the tree, then run the schema change again with --restart, which builds a new shadow tree", detail)
}

// driftRemedy ends every partition-tree-drift detail.
const driftRemedy = "pause partition maintenance on the tree, then run the schema change again with --restart, which builds a new shadow tree"

// driftDetail is the detail of a refusal of the tree rooted at
// schema.root for the one change drift.
func driftDetail(schema, root, drift string) string {
	return "the partition tree rooted at " + schema + "." + root + " changed since its shadow tree was built: " + drift + "; " + driftRemedy
}

// A partition detached, written to while it is out of the tree, and
// attached again under the same bound keeps its OID, name, parent, and
// bound, but the stream carried none of the writes made to it while it was
// detached. Attaching it writes a new pg_inherits row, so the check names
// the partition as changed.
func TestTreeDriftCheckRefusesAPartitionReattachedUnderTheSameBound(t *testing.T) {
	f := newShadowTreeFixture(t)
	tree := f.builtTree(t, ordersTree, "orders")
	f.exec(t, `ALTER TABLE %[1]s.orders DETACH PARTITION %[1]s.orders_low`)
	f.exec(t, `INSERT INTO %s.orders_low (id, region) VALUES (52, 'us')`)
	f.exec(t, `
		ALTER TABLE %[1]s.orders ATTACH PARTITION %[1]s.orders_low
			FOR VALUES FROM (0) TO (100)`)

	detail := treeDriftDetail(t, f.checkDrift(t, tree))
	assert.Equal(t, driftDetail(f.schema, "orders", f.schema+".orders_low detached and attached again under the same bound, or detaching"), detail)
}

// A partition renamed during the run is still the partition the shadow
// tree pairs, under a name the swap would not find: the check names it.
func TestTreeDriftCheckRefusesAPartitionRenamedDuringTheRun(t *testing.T) {
	f := newShadowTreeFixture(t)
	tree := f.builtTree(t, ordersTree, "orders")
	f.exec(t, `ALTER TABLE %s.orders_low RENAME TO orders_small`)

	detail := treeDriftDetail(t, f.checkDrift(t, tree))
	assert.Equal(t, driftDetail(f.schema, "orders", f.schema+".orders_low renamed to orders_small"), detail)
}

// A partition moved to another schema stays in the tree but outside the
// schema its shadow partition and the swap's renames live in.
func TestTreeDriftCheckRefusesAPartitionMovedToAnotherSchema(t *testing.T) {
	f := newShadowTreeFixture(t)
	tree := f.builtTree(t, ordersTree, "orders")
	other := testutil.NewSchema(t, f.pool)
	f.exec(t, `ALTER TABLE %s.orders_low SET SCHEMA `+pgx.Identifier{other}.Sanitize())

	detail := treeDriftDetail(t, f.checkDrift(t, tree))
	assert.Equal(t, driftDetail(f.schema, "orders", f.schema+".orders_low moved to schema "+other), detail)
}

// shipmentsTree has two sub-partitioned partitions listing the same
// regions, so a leaf can move from one to the other under the same bound.
const shipmentsTree = `
	CREATE TABLE %[1]s.shipments (
		id bigint NOT NULL,
		region text NOT NULL,
		PRIMARY KEY (id, region)
	) PARTITION BY RANGE (id);
	CREATE TABLE %[1]s.shipments_low PARTITION OF %[1]s.shipments
		FOR VALUES FROM (0) TO (100)
		PARTITION BY LIST (region);
	CREATE TABLE %[1]s.shipments_high PARTITION OF %[1]s.shipments
		FOR VALUES FROM (100) TO (200)
		PARTITION BY LIST (region);
	CREATE TABLE %[1]s.shipments_low_eu PARTITION OF %[1]s.shipments_low
		FOR VALUES IN ('eu')`

// A leaf moved to another parent under the same bound now holds that
// parent's key range, not the rows its shadow partition admits.
func TestTreeDriftCheckRefusesAPartitionMovedToAnotherParent(t *testing.T) {
	f := newShadowTreeFixture(t)
	tree := f.builtTree(t, shipmentsTree, "shipments")
	f.exec(t, `ALTER TABLE %[1]s.shipments_low DETACH PARTITION %[1]s.shipments_low_eu`)
	f.exec(t, `
		ALTER TABLE %[1]s.shipments_high ATTACH PARTITION %[1]s.shipments_low_eu
			FOR VALUES IN ('eu')`)

	detail := treeDriftDetail(t, f.checkDrift(t, tree))
	assert.Equal(t, driftDetail(f.schema, "shipments", f.schema+".shipments_low_eu now under shipments_high, was under shipments_low"), detail)
}

// readingsTree sub-partitions readings_low by a function of the key that
// lives in the fixture schema, outside pg_catalog, so the build records
// the key with the function schema-qualified.
const readingsTree = `
	CREATE FUNCTION %[1]s.bucket(id bigint) RETURNS bigint
		LANGUAGE sql IMMUTABLE
		AS 'SELECT id / 10';
	CREATE TABLE %[1]s.readings (
		id bigint NOT NULL,
		note text
	) PARTITION BY RANGE (id);
	CREATE TABLE %[1]s.readings_low PARTITION OF %[1]s.readings
		FOR VALUES FROM (0) TO (1000)
		PARTITION BY RANGE (%[1]s.bucket(id));
	CREATE TABLE %[1]s.readings_low_a PARTITION OF %[1]s.readings_low
		FOR VALUES FROM (0) TO (50)`

// A check run with the function's schema on the caller's search_path reads
// the same key the build recorded: the check reads under the catalog alone,
// so the function prints schema-qualified both times and the unchanged tree
// passes. The caller's search_path is its own again afterwards.
func TestTreeDriftCheckReadsKeysAsTheBuildDidWhateverTheCallersSearchPath(t *testing.T) {
	f := newShadowTreeFixture(t)
	tree := f.builtTree(t, readingsTree, "readings")
	tx := f.begin(t)
	_, err := tx.Exec(t.Context(), "SET LOCAL search_path = "+pgx.Identifier{f.schema}.Sanitize())
	require.NoError(t, err)

	require.NoError(t, checkTreeDrift(t.Context(), tx, tree))
	var path string
	require.NoError(t, tx.QueryRow(t.Context(), "SHOW search_path").Scan(&path))
	assert.Equal(t, f.schema, path)
}

// Renaming the function a sub-partition's key calls changes the key the
// catalog prints for it, so the check names the partition's key as
// changed, both renderings qualified by the function's schema.
func TestTreeDriftCheckRefusesAPartitionWhoseKeyChanged(t *testing.T) {
	f := newShadowTreeFixture(t)
	tree := f.builtTree(t, readingsTree, "readings")
	f.exec(t, `ALTER FUNCTION %s.bucket(bigint) RENAME TO bucket_v2`)

	detail := treeDriftDetail(t, f.checkDrift(t, tree))
	s := f.schema
	assert.Equal(t, driftDetail(s, "readings", s+`.readings_low now partitioned by "RANGE (`+s+`.bucket_v2(id))", was by "RANGE (`+s+`.bucket(id))"`), detail)
}
