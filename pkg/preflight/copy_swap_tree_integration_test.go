package preflight_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/preflight"
)

// createEventsTree builds app.events, partitioned by RANGE (id) on its
// bigint primary key, with a leaf and a sub-partitioned partition whose own
// leaves are a level down, and fills every leaf with rows so each one has
// a size of its own.
func (f copySwapShapeFixture) createEventsTree(t *testing.T) {
	t.Helper()
	f.exec(t, `
		CREATE TABLE %s.events (
			id bigint PRIMARY KEY,
			note text NOT NULL
		) PARTITION BY RANGE (id)`)
	f.exec(t, `
		CREATE TABLE %s.events_low PARTITION OF %[1]s.events
			FOR VALUES FROM (0) TO (1000)`)
	f.exec(t, `
		CREATE TABLE %s.events_high PARTITION OF %[1]s.events
			FOR VALUES FROM (1000) TO (3000)
			PARTITION BY RANGE (id)`)
	f.exec(t, `
		CREATE TABLE %s.events_high_a PARTITION OF %[1]s.events_high
			FOR VALUES FROM (1000) TO (2000)`)
	f.exec(t, `
		CREATE TABLE %s.events_high_b PARTITION OF %[1]s.events_high
			FOR VALUES FROM (2000) TO (3000)`)
	f.exec(t, `
		INSERT INTO %s.events (id, note)
		SELECT g, repeat('x', 100) FROM generate_series(0, 2999) AS g`)
}

// checkTree runs the tree admission with unlimited disk unless env says
// otherwise.
func (f copySwapShapeFixture) checkTree(t *testing.T, table string, env preflight.CopySwapEnvironment) (preflight.CopySwapTarget, error) {
	t.Helper()
	return preflight.CheckCopySwapTree(t.Context(), f.pool, f.schema, table, env)
}

var unlimitedDisk = preflight.CopySwapEnvironment{FreeDiskBytes: testutil.UnlimitedDisk}

// A partition tree's root, whose only shape cause is being partitioned, is
// proven by the tree check: the target names the root, its key, its owner,
// and its OID, and reports that it is a tree. The plain check still
// refuses the same root, and so does the shape recheck every single-
// relation step runs, so a tree target cannot reach a plain table's shadow
// build.
func TestCheckCopySwapTreeMintsATargetForARoot(t *testing.T) {
	f := newCopySwapShapeFixture(t)
	f.createEventsTree(t)

	target, err := f.checkTree(t, "events", unlimitedDisk)
	require.NoError(t, err)
	assert.True(t, target.Tree())
	assert.Equal(t, f.schema, target.Schema())
	assert.Equal(t, "events", target.Table())
	assert.Equal(t, "id", target.PKColumn())
	assert.Equal(t, preflight.PKBigint, target.PKType())
	var rootOID uint32
	var owner string
	require.NoError(t, f.pool.QueryRow(t.Context(),
		`SELECT c.oid, pg_get_userbyid(c.relowner) FROM pg_class c WHERE c.oid = $1::regclass`,
		pgx.Identifier{f.schema, "events"}.Sanitize()).Scan(&rootOID, &owner))
	assert.Equal(t, rootOID, target.OID())
	assert.Equal(t, owner, target.OwnerRole())

	_, err = preflight.CheckCopySwap(t.Context(), f.pool, f.schema, "events", unlimitedDisk)
	assert.Equal(t, preflight.CopySwapCausePartitioned, preflight.CopySwapRefusalCauseOf(err), "the plain check still refuses a tree")

	tx, err := f.pool.Begin(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() {
		if err := tx.Rollback(context.WithoutCancel(t.Context())); err != nil {
			t.Logf("roll back recheck: %v", err)
		}
	})
	err = preflight.RecheckCopySwapShape(t.Context(), tx, target)
	assert.Equal(t, preflight.CopySwapCausePartitioned, preflight.CopySwapRefusalCauseOf(err), "a single-relation step refuses a tree target")
}

// The disk headroom is twice the whole tree: a partitioned root stores
// nothing itself, so the requirement is its partitions' heap, indexes,
// and TOAST at every depth. Exactly that much free space is admitted and
// one byte less is refused; sized by the root alone it would be zero, and
// any free space at all would pass.
func TestCheckCopySwapTreeSizesTheDiskHeadroomOverEveryPartition(t *testing.T) {
	f := newCopySwapShapeFixture(t)
	f.createEventsTree(t)
	var treeBytes int64
	require.NoError(t, f.pool.QueryRow(t.Context(), `
		SELECT pg_total_relation_size($1::regclass)
		     + pg_total_relation_size($2::regclass)
		     + pg_total_relation_size($3::regclass)
		     + pg_total_relation_size($4::regclass)
		     + pg_total_relation_size($5::regclass)`,
		f.schema+".events", f.schema+".events_low", f.schema+".events_high",
		f.schema+".events_high_a", f.schema+".events_high_b").Scan(&treeBytes))
	require.Positive(t, treeBytes)
	required := 2 * treeBytes

	_, err := f.checkTree(t, "events", preflight.CopySwapEnvironment{FreeDiskBytes: required})
	require.NoError(t, err)

	_, err = f.checkTree(t, "events", preflight.CopySwapEnvironment{FreeDiskBytes: required - 1})
	var envErr *preflight.CopySwapEnvironmentError
	require.ErrorAs(t, err, &envErr)
	assert.Equal(t, preflight.CopySwapCauseDiskHeadroom, envErr.Cause)
	assert.Equal(t, required, envErr.RequiredShadowBytes)
}

// A partition another role owns is refused, named with its owner: the copy
// reads every partition as the root's owner, and the shadow tree the swap
// puts in place has that one owner. The plain check names the same cause
// beside the partitioned one. Ownership is the operator's to change, so
// once the partition is the root owner's the same tree is admitted.
func TestCheckCopySwapTreeRefusesAPartitionAnotherRoleOwns(t *testing.T) {
	f := newCopySwapShapeFixture(t)
	f.createEventsTree(t)
	role := f.schema + "_archiver"
	_, err := f.pool.Exec(t.Context(), "CREATE ROLE "+role)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := f.pool.Exec(context.WithoutCancel(t.Context()), "DROP OWNED BY "+role+"; DROP ROLE "+role)
		assert.NoError(t, err)
	})
	f.exec(t, `ALTER TABLE %s.events_high_b OWNER TO `+role)

	_, err = f.checkTree(t, "events", unlimitedDisk)
	var shapeErr *preflight.UnsupportedCopySwapShapeError
	require.ErrorAs(t, err, &shapeErr)
	assert.Equal(t, preflight.CopySwapCausePartitionOwner, shapeErr.Cause)
	assert.Equal(t, "1 partition is owned by another role than the table's owner: "+f.schema+".events_high_b owned by "+role, shapeErr.Detail)
	require.Len(t, shapeErr.Causes, 1, "the partitioned cause is the one the tree check admits")

	_, err = f.check(t, "events")
	require.ErrorAs(t, err, &shapeErr)
	var causes []preflight.CopySwapRefusalCause
	for _, c := range shapeErr.Causes {
		causes = append(causes, c.Cause)
	}
	assert.Equal(t, []preflight.CopySwapRefusalCause{preflight.CopySwapCausePartitioned, preflight.CopySwapCausePartitionOwner}, causes)

	f.exec(t, `ALTER TABLE %s.events_high_b OWNER TO CURRENT_USER`)
	_, err = f.checkTree(t, "events", unlimitedDisk)
	assert.NoError(t, err, "the same tree is admitted once the root's owner owns every partition")
}

// A partition whose DETACH PARTITION ... CONCURRENTLY is pending is refused,
// with the statement that finishes it printed, quoted: the tree no longer reads its rows, so
// the shadow tree would leave it out and the swap would leave it under the
// old tree, which the run could then not drop. The detach is cancelled by
// its statement timeout while a repeatable-read reader of the tree holds a
// snapshot it must wait out. The operator runs the printed statement as it
// is, and the tree without that partition is admitted; that FINALIZE
// succeeds proves the detach was pending.
func TestCheckCopySwapTreeRefusesAPartitionWithADetachPending(t *testing.T) {
	f := newCopySwapShapeFixture(t)
	f.createEventsTree(t)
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
	_, err = conn.Exec(t.Context(), `ALTER TABLE `+f.schema+`.events_high DETACH PARTITION `+f.schema+`.events_high_b CONCURRENTLY`)
	require.Error(t, err, "the detach waits out the reader's snapshot and is cancelled")
	_, err = conn.Exec(t.Context(), `RESET statement_timeout`)
	require.NoError(t, err)
	conn.Release()
	require.NoError(t, reader.Rollback(t.Context()))

	_, err = f.checkTree(t, "events", unlimitedDisk)
	var shapeErr *preflight.UnsupportedCopySwapShapeError
	require.ErrorAs(t, err, &shapeErr)
	assert.Equal(t, preflight.CopySwapCausePartitionDetachPending, shapeErr.Cause)
	finalize := "ALTER TABLE " + f.schema + ".events_high DETACH PARTITION " + f.schema + ".events_high_b FINALIZE"
	assert.Equal(t, "1 partition has a DETACH PARTITION ... CONCURRENTLY pending; if no detach is still running, "+
		"run this statement on the database directly, since pg-sprite does not run it: "+finalize,
		shapeErr.Detail)
	require.Len(t, shapeErr.Causes, 1)

	_, printed, found := strings.Cut(shapeErr.Detail, "does not run it: ")
	require.True(t, found, shapeErr.Detail)
	_, err = f.pool.Exec(t.Context(), printed)
	require.NoError(t, err, "the statement the detail prints runs as printed")
	_, err = f.checkTree(t, "events", unlimitedDisk)
	assert.NoError(t, err, "the tree is admitted once the detach is finished")
}

// The leaf ceiling counts the leaves that hold rows, at every depth, and not
// the sub-partitioned events_high between them: the events tree has four
// partitions and three leaves (events_low, events_high_a, events_high_b), so
// a ceiling of three admits it and a ceiling of two refuses it with the
// count.
func TestCheckCopySwapTreeRefusesMoreLeavesThanTheCeiling(t *testing.T) {
	f := newCopySwapShapeFixture(t)
	f.createEventsTree(t)

	env := unlimitedDisk
	env.MaxPartitions = 3
	_, err := f.checkTree(t, "events", env)
	require.NoError(t, err, "three leaves fit a ceiling of three")

	env.MaxPartitions = 2
	_, err = f.checkTree(t, "events", env)
	var shapeErr *preflight.UnsupportedCopySwapShapeError
	require.ErrorAs(t, err, &shapeErr)
	assert.Equal(t, preflight.CopySwapCausePartitionCount, shapeErr.Cause)
	assert.Equal(t, "the tree has 3 leaf partitions, more than the ceiling of 2", shapeErr.Detail)
	require.Len(t, shapeErr.Causes, 1)
}

// The tree check proves a root and nothing else: a partition is refused as
// one, with the root to make the change on, and a plain table is
// ErrNotPartitionTree, since CheckCopySwap is what proves it.
func TestCheckCopySwapTreeRefusesWhatIsNotARoot(t *testing.T) {
	f := newCopySwapShapeFixture(t)
	f.createEventsTree(t)
	f.exec(t, `
		CREATE TABLE %s.orders (
			id bigint PRIMARY KEY,
			total numeric NOT NULL
		)`)

	_, err := f.checkTree(t, "events_high", unlimitedDisk)
	var shapeErr *preflight.UnsupportedCopySwapShapeError
	require.ErrorAs(t, err, &shapeErr)
	assert.Equal(t, preflight.CopySwapCausePartitioned, shapeErr.Cause)
	require.GreaterOrEqual(t, len(shapeErr.Causes), 2)
	assert.Equal(t, preflight.CopySwapCausePartitionTarget, shapeErr.Causes[1].Cause)
	assert.Equal(t, "the table is a partition of the tree rooted at "+f.schema+".events", shapeErr.Causes[1].Detail)

	_, err = f.checkTree(t, "orders", unlimitedDisk)
	assert.ErrorIs(t, err, preflight.ErrNotPartitionTree)
}

// The tree check run by an engine role that is not the table's owner: it
// admits a tree the owner owns throughout, comparing each partition's owner
// to the root's and not to the connected role; it asks for replication
// access when the run decodes WAL, which the engine role lacks; and it
// refuses a statistics object on the root that the owner owns but cannot
// rename, since it holds no CREATE on that object's schema.
func TestCheckCopySwapTreeAsAnEngineRole(t *testing.T) {
	f := newStatisticsFixture(t)
	f.grant(t, fmt.Sprintf(`
		CREATE TABLE %[1]s.events (
		    id  bigint PRIMARY KEY,
		    qty integer NOT NULL,
		    sku text NOT NULL
		) PARTITION BY RANGE (id);
		CREATE TABLE %[1]s.events_low PARTITION OF %[1]s.events
		    FOR VALUES FROM (0) TO (1000);
		ALTER TABLE %[1]s.events OWNER TO %[2]s;
		ALTER TABLE %[1]s.events_low OWNER TO %[2]s`,
		f.schema, pgx.Identifier{f.owner}.Sanitize()))
	check := func(env preflight.CopySwapEnvironment) error {
		env.FreeDiskBytes = testutil.UnlimitedDisk
		_, err := preflight.CheckCopySwapTree(t.Context(), f.engine, f.schema, "events", env)
		return err
	}
	require.NoError(t, check(preflight.CopySwapEnvironment{}), "the owner owns the whole tree")

	var privErr *preflight.PrivilegeError
	require.ErrorAs(t, check(preflight.CopySwapEnvironment{LogicalDecoding: true}), &privErr,
		"a run that decodes WAL needs replication access")

	other := testutil.NewSchema(t, f.admin)
	f.grant(t, fmt.Sprintf(`
		CREATE STATISTICS %[1]s.events_stat (ndistinct) ON qty, sku FROM %[2]s.events;
		ALTER STATISTICS %[1]s.events_stat OWNER TO %[3]s`,
		other, f.schema, pgx.Identifier{f.owner}.Sanitize()))
	require.ErrorAs(t, check(preflight.CopySwapEnvironment{}), &privErr,
		"the owner cannot create in the statistics object's schema")
}

// beginRecheck opens the transaction a recheck runs in, rolled back when
// the test ends.
func (f copySwapShapeFixture) beginRecheck(t *testing.T) pgx.Tx {
	t.Helper()
	tx, err := f.pool.Begin(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() {
		if err := tx.Rollback(context.WithoutCancel(t.Context())); err != nil {
			t.Logf("roll back recheck: %v", err)
		}
	})
	return tx
}

// The copy keys every leaf on the proof's key column. A root whose key was
// renamed away after the proof, with a non-unique column taking the old
// name, keeps its OID and still has a supported key, so only a comparison
// with the proof's key column and type refuses it.
func TestRecheckCopySwapTreeShapeRefusesAPrimaryKeyRenamedAway(t *testing.T) {
	f := newCopySwapShapeFixture(t)
	f.createEventsTree(t)
	target, err := f.checkTree(t, "events", unlimitedDisk)
	require.NoError(t, err)
	require.NoError(t, preflight.RecheckCopySwapTreeShape(t.Context(), f.beginRecheck(t), target), "the unchanged tree rechecks")

	f.exec(t, `ALTER TABLE %s.events RENAME COLUMN id TO event_id`)
	f.exec(t, `ALTER TABLE %s.events ADD COLUMN id bigint NOT NULL DEFAULT 0`)

	err = preflight.RecheckCopySwapTreeShape(t.Context(), f.beginRecheck(t), target)
	require.ErrorIs(t, err, preflight.ErrCopySwapProofMismatch)
}

// A shadow build lists the leaves it mirrors in a read of its own, after
// the recheck counted them, so the proof judges that list against the
// ceiling it was admitted under: a tree of three leaves admitted under a
// ceiling of three takes three, and a fourth attached between the two
// reads is refused for the leaf count.
func TestCopySwapTargetAdmitsLeavesUpToItsCeiling(t *testing.T) {
	f := newCopySwapShapeFixture(t)
	f.createEventsTree(t)
	target, err := f.checkTree(t, "events", preflight.CopySwapEnvironment{FreeDiskBytes: testutil.UnlimitedDisk, MaxPartitions: 3})
	require.NoError(t, err)

	require.NoError(t, target.AdmitLeafCount(3))
	err = target.AdmitLeafCount(4)
	assert.Equal(t, preflight.CopySwapCausePartitionCount, preflight.CopySwapRefusalCauseOf(err))
}
