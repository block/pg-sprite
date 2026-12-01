package cli

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/schemadiff"
)

// A pull over a schema holding an abandoned build, a build still running and
// an entry the recovery quarantined reports each by its state: the abandoned
// build gets the drop or rebuild fix, the running build is waited for rather
// than dropped under its builder, and the quarantined entry, which the
// recovery drops itself, is not reported at all.
func TestPullReportsEachLeftOutIndexByItsBuildState(t *testing.T) {
	url := testutil.StartPostgres(t)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	schema := testutil.NewSchema(t, pool)

	_, err = pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %[1]s.events (id bigint PRIMARY KEY, name text NOT NULL);
		INSERT INTO %[1]s.events VALUES (1, 'a'), (2, 'a');
		CREATE TABLE %[1]s.orders (id bigint PRIMARY KEY, total int);
		INSERT INTO %[1]s.orders VALUES (1, 7)`, schema))
	require.NoError(t, err)
	for _, name := range []string{"events_name_key", "events_name_dup"} {
		_, err = pool.Exec(t.Context(), fmt.Sprintf("CREATE UNIQUE INDEX CONCURRENTLY %s ON %s.events (name)", name, schema))
		require.ErrorContains(t, err, "23505")
	}
	_, err = pool.Exec(t.Context(), fmt.Sprintf("ALTER INDEX %s.events_name_dup RENAME TO pgsprite_abandoned_4242", schema))
	require.NoError(t, err)

	// A repeatable-read snapshot holds the orders build in its wait for older
	// snapshots, after its catalog entry exists and before it is valid.
	blocker, err := pool.BeginTx(t.Context(), pgx.TxOptions{IsoLevel: pgx.RepeatableRead})
	require.NoError(t, err)
	var n int
	require.NoError(t, blocker.QueryRow(t.Context(), fmt.Sprintf("SELECT count(*) FROM %s.orders", schema)).Scan(&n))
	buildCtx, cancelBuild := context.WithCancel(t.Context())
	done := make(chan error, 1)
	t.Cleanup(func() {
		cancelBuild()
		select {
		case err := <-done:
			t.Logf("the cancelled build returned: %v", err)
		case <-time.After(30 * time.Second):
			t.Error("the cancelled build did not return")
		}
		require.NoError(t, blocker.Rollback(context.WithoutCancel(t.Context())))
	})
	go func() {
		_, err := pool.Exec(buildCtx, fmt.Sprintf("CREATE INDEX CONCURRENTLY orders_total_idx ON %s.orders (total)", schema))
		done <- err
	}()
	var builder uint32
	require.Eventually(t, func() bool {
		got, err := schemadiff.ListInvalidIndexes(t.Context(), pool, schema)
		require.NoError(t, err)
		for _, ix := range got {
			if ix.Name == "orders_total_idx" && ix.BuilderPID != 0 {
				builder = ix.BuilderPID
				return true
			}
		}
		return false
	}, 30*time.Second, 50*time.Millisecond, "the blocked build must show as building its index")

	outDir := filepath.Join(t.TempDir(), "pulled")
	cmd := &PullCmd{DBFlags: DBFlags{URL: url}, Schema: schema, Out: outDir}
	var out strings.Builder
	require.NoError(t, cmd.run(t.Context(), &out))

	events := filepath.Join(outDir, "events.sql")
	orders := filepath.Join(outDir, "orders.sql")
	assert.Equal(t, "PULLED  events -> "+events+"\n"+
		"  left out index events_name_key: invalid, a concurrent build that did not finish; drop it with DROP INDEX CONCURRENTLY, or rebuild it with REINDEX INDEX CONCURRENTLY\n"+
		"PULLED  orders -> "+orders+"\n"+
		fmt.Sprintf("  left out index orders_total_idx: still being built by backend %d; once the build finishes, remove %s and pull again, since this file would drop the index\n", builder, orders)+
		"Summary: 2 pulled, 0 refused, 0 errors\n", out.String())
}
