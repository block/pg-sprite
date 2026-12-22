package schemachange

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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
	tree, err := buildShadowTree(t.Context(), tx, f.schema, root, owner)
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
