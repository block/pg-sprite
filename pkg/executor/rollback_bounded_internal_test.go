package executor

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/progress"
	"github.com/block/pg-sprite/pkg/schemadiff"
	"github.com/block/pg-sprite/pkg/statement"
)

// startWithSchema starts a server, creates a schema on it, runs setup there
// with %[1]s standing for the schema, and returns the server's URL, a pool
// on it, and the schema.
func startWithSchema(t *testing.T, setup string) (string, *pgxpool.Pool, string) {
	t.Helper()
	url := testutil.StartPostgres(t)
	direct, err := pgxpool.New(t.Context(), url)
	require.NoError(t, err)
	t.Cleanup(direct.Close)
	schema := testutil.NewSchema(t, direct)
	_, err = direct.Exec(t.Context(), fmt.Sprintf(setup, schema))
	require.NoError(t, err)
	return url, direct, schema
}

// indexDefinition reads the definition of schema.index as a plan carries it.
func indexDefinition(t *testing.T, direct *pgxpool.Pool, schema, index string) string {
	t.Helper()
	var def string
	require.NoError(t, direct.QueryRow(t.Context(),
		"SELECT pg_get_indexdef(format('%I.%I', $1::text, $2::text)::regclass)", schema, index).Scan(&def))
	return def
}

var stoppedBlockingBudget = BlockingBudget{LockTimeout: time.Second, StatementTimeout: 10 * time.Second}

var stoppedBudget = Budget{LockTimeout: time.Second, StatementTimeout: 10 * time.Second}

// An accepted blocking DROP INDEX stopped once it holds the table's ACCESS
// EXCLUSIVE lock, before its replica identity check, gives way at the
// rollback's cap.
func TestAcceptedBlockingStoppedUnderItsLockRollsBackWithinTheCap(t *testing.T) {
	url, direct, schema := startWithSchema(t, `
		CREATE TABLE %[1]s.t (
		    id int PRIMARY KEY,
		    c  int
		);
		CREATE INDEX t_c ON %[1]s.t (c)`)
	table := pgx.Identifier{schema, "t"}
	testutil.RequireRollbackGivesWay(t, testutil.StoppedTransaction{
		URL: url, Direct: direct, StallAfter: "LOCK TABLE", Locked: table.Sanitize(), Cap: dbconn.RollbackTimeout,
		Run: func(ctx context.Context, pool *pgxpool.Pool) error {
			_, err := ExecuteAcceptedBlocking(ctx, pool, "DROP INDEX "+pgx.Identifier{schema, "t_c"}.Sanitize(), table, stoppedBlockingBudget)
			return err
		},
	})
}

// A blocking drop of a partitioned index stopped once it holds the tree's
// ACCESS EXCLUSIVE lock, before it reads the index, gives way at the
// rollback's cap.
func TestBlockingPartitionedIndexDropStoppedUnderItsLockRollsBackWithinTheCap(t *testing.T) {
	url, direct, schema := startWithSchema(t, `
		CREATE TABLE %[1]s.events (
		    id int,
		    c  int
		) PARTITION BY RANGE (id);
		CREATE TABLE %[1]s.events_1 PARTITION OF %[1]s.events FOR VALUES FROM (0) TO (100);
		CREATE INDEX events_c_idx ON %[1]s.events (c)`)
	definition := indexDefinition(t, direct, schema, "events_c_idx")
	testutil.RequireRollbackGivesWay(t, testutil.StoppedTransaction{
		URL: url, Direct: direct, StallAfter: "LOCK TABLE", Locked: pgx.Identifier{schema, "events"}.Sanitize(), Cap: dbconn.RollbackTimeout,
		Run: func(ctx context.Context, pool *pgxpool.Pool) error {
			_, err := ExecuteBlockingPartitionedIndexDrop(ctx, pool, schema, "events", "events_c_idx", definition, stoppedBlockingBudget)
			return err
		},
	})
}

// The drop of an unfinished partitioned index build stopped once it holds
// the tree's ACCESS EXCLUSIVE lock gives way at the rollback's cap. The
// index is built ON ONLY the parent, so it stays invalid: the leftover an
// unfinished build leaves. The test drives the drop's transaction directly;
// DropUnfinishedPartitionedIndex only wraps it in the parent's advisory
// lock, on a dedicated session outside the pool.
func TestUnfinishedPartitionedIndexDropStoppedUnderItsLockRollsBackWithinTheCap(t *testing.T) {
	url, direct, schema := startWithSchema(t, `
		CREATE TABLE %[1]s.events (
		    id int,
		    c  int
		) PARTITION BY RANGE (id);
		CREATE TABLE %[1]s.events_1 PARTITION OF %[1]s.events FOR VALUES FROM (0) TO (100);
		CREATE INDEX events_c_idx ON ONLY %[1]s.events (c)`)
	definition := indexDefinition(t, direct, schema, "events_c_idx")
	testutil.RequireRollbackGivesWay(t, testutil.StoppedTransaction{
		URL: url, Direct: direct, StallAfter: "LOCK TABLE", Locked: pgx.Identifier{schema, "events"}.Sanitize(), Cap: dbconn.RollbackTimeout,
		Run: func(ctx context.Context, pool *pgxpool.Pool) error {
			_, err := dropUnfinishedPartitionedIndex(ctx, pool, schema, "events", "events_c_idx", definition, stoppedBlockingBudget, progress.WallClock{})
			return err
		},
	})
}

// A table drop stopped once it holds the table's ACCESS EXCLUSIVE lock,
// before it rereads the table, gives way at the rollback's cap.
func TestDropTableStoppedUnderItsLockRollsBackWithinTheCap(t *testing.T) {
	url, direct, schema := startWithSchema(t, `
		CREATE TABLE %[1]s.t (
		    id int PRIMARY KEY
		)`)
	m, err := schemadiff.Introspect(t.Context(), direct, schema, "t")
	require.NoError(t, err)
	definition := schemadiff.DroppedTableDefinition(m)
	testutil.RequireRollbackGivesWay(t, testutil.StoppedTransaction{
		URL: url, Direct: direct, StallAfter: "LOCK TABLE ONLY", Locked: pgx.Identifier{schema, "t"}.Sanitize(), Cap: dbconn.RollbackTimeout,
		Run: func(ctx context.Context, pool *pgxpool.Pool) error {
			return ExecuteDropTable(ctx, pool, schema, "t", definition, stoppedBudget, DefaultRetryPolicy())
		},
	})
}

// A statistics refresh stopped once its budgets are set, before it reads
// the tables it covers, gives way at the rollback's cap.
func TestRefreshTableStatisticsStoppedRollsBackWithinTheCap(t *testing.T) {
	url, direct, schema := startWithSchema(t, `
		CREATE TABLE %[1]s.t (
		    id int PRIMARY KEY
		)`)
	pt, err := preflight.CheckTable(t.Context(), direct, schema, "t", preflight.NoSizeLimit)
	require.NoError(t, err)
	testutil.RequireRollbackGivesWay(t, testutil.StoppedTransaction{
		URL: url, Direct: direct, StallAfter: "SET LOCAL lock_timeout", Cap: dbconn.RollbackTimeout,
		Run: func(ctx context.Context, pool *pgxpool.Pool) error {
			_, err := RefreshTableStatistics(ctx, pool, pt, stoppedBudget)
			return err
		},
	})
}

// The optimistic and create paths' attempt stopped once its budgets are
// set, before its standby check, gives way at the rollback's cap.
func TestOptimisticAttemptStoppedRollsBackWithinTheCap(t *testing.T) {
	url, direct, schema := startWithSchema(t, `
		CREATE TABLE %[1]s.t (
		    id int PRIMARY KEY
		)`)
	st, err := statement.ParseOne("ALTER TABLE " + pgx.Identifier{schema, "t"}.Sanitize() + " ADD COLUMN c int")
	require.NoError(t, err)
	testutil.RequireRollbackGivesWay(t, testutil.StoppedTransaction{
		URL: url, Direct: direct, StallAfter: "SET LOCAL lock_timeout", Cap: dbconn.RollbackTimeout,
		Run: func(ctx context.Context, pool *pgxpool.Pool) error {
			return executeBoundedAttemptAs(ctx, pool, st, stoppedBudget, AttemptSearchPath(schema, nil), "", nil, nil)
		},
	})
}
