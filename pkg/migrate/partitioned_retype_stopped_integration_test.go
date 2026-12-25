package migrate_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/migrate"
	"github.com/block/pg-sprite/pkg/verdict"
)

// retypeCopiesOn lists the index copies an online retype left on the
// partitions of schema.table, at every depth, each schema-qualified with
// every identifier quoted, sorted: the indexes whose name carries the
// copies' prefix.
func retypeCopiesOn(t *testing.T, pool *pgxpool.Pool, schema, table string) []string {
	t.Helper()
	rows, err := pool.Query(t.Context(), `
		SELECT n.nspname, c.relname
		  FROM pg_partition_tree(format('%I.%I', $1::text, $2::text)::regclass) t
		  JOIN pg_index i ON i.indrelid = t.relid
		  JOIN pg_class c ON c.oid = i.indexrelid
		  JOIN pg_namespace n ON n.oid = c.relnamespace
		 WHERE c.relname LIKE 'pgsprite\_retype\_%'
		 ORDER BY 1, 2`, schema, table)
	require.NoError(t, err)
	copies, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (string, error) {
		var nspname, relname string
		err := row.Scan(&nspname, &relname)
		return pgx.Identifier{nspname, relname}.Sanitize(), err
	})
	require.NoError(t, err)
	return copies
}

// The online retype of orders.note builds a copy of orders_note_idx's index
// on each of the two partitions, then waits for the swap's lock behind a
// session that holds orders and does not let go, and stops once its holder
// wait runs out. Nothing drops the copies, since a rerun of the same
// statement reuses them. The failed verdict names each copy the catalog
// holds, in retype_index_copies and in the detail with the DROP INDEX
// CONCURRENTLY that removes it, and those statements remove every copy.
func TestRunNamesTheIndexCopiesAStoppedOnlineRetypeLeaves(t *testing.T) {
	pool, schema := retypeOrders(t)
	holder, err := pool.Acquire(t.Context())
	require.NoError(t, err)
	// Released inside its transaction, as when an assertion stops the test
	// early, the connection is closed, which ends the hold.
	defer holder.Release()
	holdTx, err := holder.Begin(t.Context())
	require.NoError(t, err)
	_, err = holdTx.Exec(t.Context(), fmt.Sprintf(`LOCK TABLE ONLY %s.orders IN ACCESS SHARE MODE`, pgx.Identifier{schema}.Sanitize()))
	require.NoError(t, err)
	opts := retypeRunOptions(pool)
	opts.Retry = executor.DefaultRetryPolicy()
	opts.Retry.HolderWait = time.Second
	st := parseOne(t, fmt.Sprintf(`ALTER TABLE %s.orders ALTER COLUMN note TYPE varchar(20)`, schema))

	v, err := migrate.Run(t.Context(), pool, st, opts)

	require.Error(t, err)
	require.Equal(t, verdict.OutcomeFailed, v.Outcome, v.Detail)
	left := retypeCopiesOn(t, pool, schema, "orders")
	require.Len(t, left, 2, "one copy on each partition")
	assert.ElementsMatch(t, left, v.RetypeIndexCopies)
	for _, name := range left {
		assert.Contains(t, v.Detail, "DROP INDEX CONCURRENTLY "+name+";")
	}
	assert.Equal(t, "character varying(10)", columnTypeOf(t, pool, schema, "orders_2026", "note"))

	require.NoError(t, holdTx.Rollback(t.Context()))
	for _, name := range v.RetypeIndexCopies {
		_, err := pool.Exec(t.Context(), "DROP INDEX CONCURRENTLY "+name)
		require.NoError(t, err)
	}
	assert.Empty(t, retypeCopiesOn(t, pool, schema, "orders"))
}
