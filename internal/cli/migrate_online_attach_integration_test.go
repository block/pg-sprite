package cli

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/planner"
	"github.com/block/pg-sprite/pkg/router"
	"github.com/block/pg-sprite/pkg/verdict"
)

// An ATTACH PARTITION with a FOR VALUES bound plans as the online attach:
// the dry run reports it executable with the online-attach execution and
// attaches nothing, and the apply attaches the table, which then carries the
// bound the statement gave it. A DEFAULT bound has no online path and stays
// rewrite-required.
func TestMigrateAlterAttachesAPartitionOnline(t *testing.T) {
	url := testutil.StartPostgres(t)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	schema := testutil.NewSchema(t, pool)
	_, err = pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %[1]s.orders (
		    id  bigint NOT NULL,
		    day date NOT NULL,
		    CONSTRAINT orders_pkey PRIMARY KEY (id, day)
		) PARTITION BY RANGE (day);
		CREATE TABLE %[1]s.orders_2026 PARTITION OF %[1]s.orders
		    FOR VALUES FROM ('2026-01-01') TO ('2027-01-01');
		CREATE TABLE %[1]s.orders_2027 (id bigint, day date);
		INSERT INTO %[1]s.orders_2027 SELECT g, DATE '2027-01-01' + (g %% 365) FROM generate_series(1, 200) g;
		CREATE TABLE %[1]s.orders_other (id bigint NOT NULL, day date NOT NULL)`, schema))
	require.NoError(t, err)
	boundOf := func(table string) string {
		var bound string
		require.NoError(t, pool.QueryRow(t.Context(),
			fmt.Sprintf(`SELECT COALESCE(pg_get_expr(relpartbound, oid), '') FROM pg_class WHERE oid = '%s.%s'::regclass`, schema, table)).Scan(&bound))
		return bound
	}
	alter := fmt.Sprintf(`ALTER TABLE %[1]s.orders ATTACH PARTITION %[1]s.orders_2027 FOR VALUES FROM ('2027-01-01') TO ('2028-01-01')`, schema)

	report := dryRunPlan(t, url, alter)
	assert.Equal(t, router.DispositionExecute, report.Disposition)
	require.Len(t, report.Statements, 1)
	assert.Equal(t, planner.ExecutionOnlineAttach, report.Statements[0].Execution)
	assert.Empty(t, report.Statements[0].Guidance)
	assert.Empty(t, boundOf("orders_2027"), "the dry run attaches nothing")

	v, err := runMigrate(t, newMigrateCmd(url, alter))
	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeExecuted, v.Outcome)
	assert.Equal(t, schema+".orders", v.Table)
	assert.Contains(t, v.Detail, "then attached it FOR VALUES FROM ('2027-01-01') TO ('2028-01-01')")
	assert.Equal(t, "FOR VALUES FROM ('2027-01-01') TO ('2028-01-01')", boundOf("orders_2027"))

	deflt := dryRunPlan(t, url, fmt.Sprintf(`ALTER TABLE %[1]s.orders ATTACH PARTITION %[1]s.orders_other DEFAULT`, schema))
	assert.Equal(t, router.DispositionRewriteRequired, deflt.Disposition)
	require.Len(t, deflt.Statements, 1)
	assert.NotEqual(t, planner.ExecutionOnlineAttach, deflt.Statements[0].Execution)
}
