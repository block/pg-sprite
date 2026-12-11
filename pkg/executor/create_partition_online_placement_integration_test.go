package executor

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/preflight"
)

// These tests pin where the online create of a partition places its table
// when the parent's placement changes under it, and how a role that may not
// use the parent's tablespace is refused.

// placementWaitDeadline bounds each wait for the online create to reach a
// point the test acts at.
const placementWaitDeadline = 30 * time.Second

// A SET TABLESPACE on the parent that holds its lock when the online create
// opens the transaction that creates its table, and commits while the
// create waits, moves the new partition with it: the create takes ACCESS
// SHARE on the parent before it reads the parent's tablespace, so it reads
// the tablespace the ALTER committed. Read before the lock, the tablespace
// would be the one the parent recorded before the ALTER, and the LIKE,
// which waits for the ALTER, would create the table in the default
// tablespace, where the plain statement no longer places a partition. The
// test parks the run between its checks of the parent, whose own read of
// the parent would wait for the ALTER first, and that transaction.
func TestCreatePartitionOnlineReadsTheParentsTablespaceUnderItsLock(t *testing.T) {
	testutil.SkipOnSharedServer(t, "creates a tablespace directory on the server's filesystem")
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		tablespace := testutil.NewTablespace(t, f.pool, f.schema)
		f.exec(t, `
			CREATE TABLE %[1]s.events (
				id bigint NOT NULL,
				day date NOT NULL
			) PARTITION BY RANGE (day)`)
		pt, err := preflight.CheckTable(t.Context(), f.pool, f.schema, "events", preflight.NoSizeLimit)
		require.NoError(t, err)

		mover, err := f.pool.Begin(t.Context())
		require.NoError(t, err)
		t.Cleanup(func() { _ = mover.Rollback(context.WithoutCancel(t.Context())) })

		parked := make(chan struct{})
		release := make(chan struct{})
		// The parked run holds a pool connection, so it is released before
		// the fixture closes the pool, whichever way the test ends.
		releaseRun := sync.OnceFunc(func() { close(release) })
		t.Cleanup(releaseRun)
		o := attachFlowOptions
		o.afterParentChecked = func() {
			close(parked)
			<-release
		}
		done := make(chan error, 1)
		go func() {
			_, err := CreatePartitionOnline(t.Context(), dbconn.Config{URL: f.url}, f.pool, pt,
				fmt.Sprintf(createEvents2027Online, f.schema), o)
			done <- err
		}()
		select {
		case <-parked:
		case <-time.After(placementWaitDeadline):
			t.Fatal("the online create must reach the end of its checks of the parent")
		}

		_, err = mover.Exec(t.Context(), fmt.Sprintf(`ALTER TABLE %s.events SET TABLESPACE %s`, f.schema, tablespace))
		releaseRun()
		require.NoError(t, err)
		require.Eventually(t, func() bool {
			waiting, err := testutil.BlockedBy(t.Context(), f.pool, mover.Conn().PgConn().PID())
			return err == nil && waiting
		}, placementWaitDeadline, 25*time.Millisecond, "the online create must wait on the ALTER's lock on the parent")
		require.NoError(t, mover.Commit(t.Context()))

		select {
		case err := <-done:
			require.NoError(t, err)
		case <-time.After(placementWaitDeadline):
			t.Fatal("the online create must finish once the ALTER commits")
		}
		assert.Equal(t, tablespace, f.tablespaceOf(t, "events_2027"))

		// The control: the plain statement, run after the ALTER, places its
		// partition in the same tablespace.
		f.exec(t, `CREATE TABLE %[1]s.events_2028 PARTITION OF %[1]s.events
			FOR VALUES FROM ('2028-01-01') TO ('2029-01-01')`)
		assert.Equal(t, tablespace, f.tablespaceOf(t, "events_2028"))
	})
}

// A role that owns the parent but holds no CREATE on the tablespace the
// parent records for its partitions is refused by the server when the
// online create creates its table, as the plain statement is: PostgreSQL
// checks the privilege on a partition's tablespace whether the statement
// names it or the parent supplies it. The refusal is the server's
// permission error (SQLSTATE 42501) under the fallback code, so a host
// reads the cause from the error chain; nothing is created, and once the
// role holds the grant the same run creates and attaches the partition.
func TestCreatePartitionOnlineIsRefusedWithoutCreateOnTheParentsTablespace(t *testing.T) {
	testutil.SkipOnSharedServer(t, "creates a tablespace directory on the server's filesystem")
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		f := newFixture(t)
		// The role is created before the tablespace so its drop runs after
		// the tablespace's cleanup drops the schema and the parent it owns.
		role := testutil.NewRole(t, f.pool, "LOGIN PASSWORD 'owner'")
		tablespace := testutil.NewTablespace(t, f.pool, f.schema)
		f.exec(t, `
			CREATE TABLE %[1]s.events (
				id bigint NOT NULL,
				day date NOT NULL
			) PARTITION BY RANGE (day) TABLESPACE `+tablespace)
		f.exec(t, `
			GRANT USAGE, CREATE ON SCHEMA %[1]s TO `+role+`;
			ALTER TABLE %[1]s.events OWNER TO `+role)

		// The role logs in itself: the run's lock session confirms it is
		// the session holding the parent's lock by reading its own start,
		// which a session that switched to the role cannot.
		asRole := dbconn.Config{
			URL: f.url,
			BeforeConnect: func(_ context.Context, cc *pgx.ConnConfig) error {
				cc.User = role
				cc.Password = "owner"
				return nil
			},
		}
		rolePool, err := dbconn.NewPool(t.Context(), asRole)
		require.NoError(t, err)
		t.Cleanup(rolePool.Close)
		pt, err := preflight.CheckTable(t.Context(), rolePool, f.schema, "events", preflight.NoSizeLimit)
		require.NoError(t, err)
		create := fmt.Sprintf(createEvents2027Online, f.schema)

		_, err = CreatePartitionOnline(t.Context(), asRole, rolePool, pt, create, attachFlowOptions)
		var pgErr *pgconn.PgError
		require.ErrorAs(t, err, &pgErr)
		assert.Equal(t, "42501", pgErr.Code)
		assert.Equal(t, CodeExecutionFailed, OutcomeCode(err))
		assert.False(t, OutcomeCode(err).Permanent())
		assert.False(t, f.tableExists(t, "events_2027"), "the refused create leaves nothing under the name")

		// The control: the plain statement, run as the role, is refused
		// with the same SQLSTATE.
		_, err = rolePool.Exec(t.Context(), create)
		require.ErrorAs(t, err, &pgErr)
		assert.Equal(t, "42501", pgErr.Code)

		_, err = f.pool.Exec(t.Context(), `GRANT CREATE ON TABLESPACE `+tablespace+` TO `+role)
		require.NoError(t, err)
		rep, err := CreatePartitionOnline(t.Context(), asRole, rolePool, pt, create, attachFlowOptions)
		require.NoError(t, err)
		assert.True(t, rep.Attached)
		assert.Equal(t, tablespace, f.tablespaceOf(t, "events_2027"))
	})
}
