package migrate_test

import (
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/migrate"
	"github.com/block/pg-sprite/pkg/statement"
	"github.com/block/pg-sprite/pkg/verdict"
)

// A column the parent declares NOT NULL that the online attach cannot set
// NOT NULL without a scan is refused by the dry run's admission and by the
// run alike, before the table gets anything: no bound proof is added first.
func TestRunRefusesAnAttachWhoseNotNullColumnNeedsAScan(t *testing.T) {
	withAttachServer(t, func(t *testing.T, newSchema func(t *testing.T) (*pgxpool.Pool, migrate.Options, string)) {
		// For a column of a composite type, IS NOT NULL is the row test, so
		// no CHECK lets SET NOT NULL on the nullable column skip its scan:
		// a shape the route does not take, a capability boundary.
		t.Run("a nullable composite column", func(t *testing.T) {
			pool, opts, schema := newSchema(t)
			_, err := pool.Exec(t.Context(), fmt.Sprintf(`
				CREATE TYPE %[1]s.pair AS (
				    a int,
				    b int
				);
				ALTER TABLE %[1]s.orders
				    ADD COLUMN p %[1]s.pair NOT NULL;
				ALTER TABLE %[1]s.orders_2027
				    ADD COLUMN p %[1]s.pair`, schema))
			require.NoError(t, err)
			v := requireAttachRefusedUpFront(t, pool, opts, schema)
			assert.Equal(t, verdict.ClassCapabilityBoundary, v.Class)
		})

		// On PostgreSQL 18 a not-null constraint can be NOT VALID, which
		// setting the column NOT NULL would validate under ACCESS
		// EXCLUSIVE: the statement runs once an operator validates it, so
		// the refusal is environmental.
		t.Run("a NOT VALID not-null constraint", func(t *testing.T) {
			pool, opts, schema := newSchema(t)
			var major int
			require.NoError(t, pool.QueryRow(t.Context(), "SELECT current_setting('server_version_num')::int / 10000").Scan(&major))
			if major < 18 {
				t.Skipf("a NOT VALID not-null constraint needs PostgreSQL 18, have %d", major)
			}
			_, err := pool.Exec(t.Context(), fmt.Sprintf(`
				ALTER TABLE %[1]s.orders_2027
				    ADD CONSTRAINT orders_2027_id_not_null NOT NULL id NOT VALID`, schema))
			require.NoError(t, err)
			v := requireAttachRefusedUpFront(t, pool, opts, schema)
			assert.Equal(t, verdict.ClassEnvironmental, v.Class)
		})
	})
}

// The online create's resume takes an empty standalone table under the
// name as it is, so a column of it the parent declares NOT NULL that the
// attach cannot set NOT NULL without a scan is refused before the create
// step is recorded: here a nullable composite column, whose IS NOT NULL is
// the row test no CHECK can stand in for. The dry run and the run refuse it
// alike, as a capability boundary, and the table is left standalone.
func TestRunRefusesACreateOverAStandaloneTableWhoseNotNullColumnNeedsAScan(t *testing.T) {
	withAttachServer(t, func(t *testing.T, newSchema func(t *testing.T) (*pgxpool.Pool, migrate.Options, string)) {
		pool, opts, schema := newSchema(t)
		_, err := pool.Exec(t.Context(), fmt.Sprintf(`
			CREATE TYPE %[1]s.pair AS (
			    a int,
			    b int
			);
			ALTER TABLE %[1]s.orders
			    ADD COLUMN p %[1]s.pair NOT NULL;
			CREATE TABLE %[1]s.orders_2028 (LIKE %[1]s.orders);
			ALTER TABLE %[1]s.orders_2028
			    ALTER COLUMN p DROP NOT NULL`, schema))
		require.NoError(t, err)
		sql := fmt.Sprintf(createOrders2028, schema)
		created, ok, err := statement.CreatedPartition(sql)
		require.NoError(t, err)
		require.True(t, ok)

		dry, refused, _, err := migrate.AdmitCreatePartitionCatalog(t.Context(), pool, parseOne(t, sql), parseOne(t, created.AttachSQL), opts)
		require.NoError(t, err)
		require.True(t, refused)
		v, err := migrate.Run(t.Context(), pool, parseOne(t, sql), opts)
		require.NoError(t, err)

		requireRefusedAlike(t, dry, v)
		assert.Equal(t, verdict.ClassCapabilityBoundary, v.Class)
		assert.Empty(t, partitionBoundOf(t, pool, schema, "orders_2028"), "the table is still standalone")
	})
}

// requireAttachRefusedUpFront asserts that the dry run's admission and the
// run of attachOrders2027 refuse it alike (requireRefusedAlike), and that
// orders_2027 is neither attached nor given a constraint. It returns the
// run's verdict.
func requireAttachRefusedUpFront(t *testing.T, pool *pgxpool.Pool, opts migrate.Options, schema string) verdict.Verdict {
	t.Helper()
	attach := fmt.Sprintf(attachOrders2027, schema)

	dry, refused, _, err := migrate.AdmitOnlineAttachCatalog(t.Context(), pool, parseOne(t, attach), schema, []string{attach}, false)
	require.NoError(t, err)
	require.True(t, refused)
	v, err := migrate.Run(t.Context(), pool, parseOne(t, attach), opts)
	require.NoError(t, err)

	requireRefusedAlike(t, dry, v)
	assert.Empty(t, partitionBoundOf(t, pool, schema, "orders_2027"))
	assert.Zero(t, constraintsOn(t, pool, schema, "orders_2027"), "nothing was added")
	return v
}

// requireRefusedAlike asserts that the dry run's verdict dry and the run's
// verdict v both refuse the statement as unsupported, of the same class and
// with the same detail.
func requireRefusedAlike(t *testing.T, dry, v verdict.Verdict) {
	t.Helper()
	assert.Equal(t, verdict.OutcomeRefused, dry.Outcome)
	assert.Equal(t, verdict.ReasonUnsupportedStatement, dry.Reason)
	assert.Equal(t, verdict.OutcomeRefused, v.Outcome, v.Detail)
	assert.Equal(t, verdict.ReasonUnsupportedStatement, v.Reason)
	assert.Equal(t, dry.Class, v.Class, "the dry run and the run refuse alike")
	assert.Equal(t, dry.Detail, v.Detail, "the dry run and the run refuse alike")
}
