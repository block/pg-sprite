package migrate_test

import (
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/migrate"
	"github.com/block/pg-sprite/pkg/verdict"
)

// refuseForeignKeysPool returns a pool on a fresh schema holding users and
// an orders table with no foreign key, and the schema's name. ordersSuffix,
// when set, is SQL run after them with %[1]s standing for the schema.
func refuseForeignKeysPool(t *testing.T, ordersSuffix string) (*pgxpool.Pool, string) {
	t.Helper()
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: testutil.StartPostgres(t)})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	schema := testutil.NewSchema(t, pool)
	_, err = pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %[1]s.users (id bigint PRIMARY KEY);
		CREATE TABLE %[1]s.orders (id bigint PRIMARY KEY, user_id bigint NOT NULL)`, schema))
	require.NoError(t, err)
	if ordersSuffix != "" {
		_, err = pool.Exec(t.Context(), fmt.Sprintf(ordersSuffix, schema))
		require.NoError(t, err)
	}
	return pool, schema
}

// A desired-state run asked to refuse foreign keys refuses a file that adds
// one to an existing table, with the project's rule and its remedy, and
// adds nothing: the run executes no statement of the plan.
func TestRunDesiredRefuseForeignKeysAddsNoKey(t *testing.T) {
	pool, schema := refuseForeignKeysPool(t, "")

	res, err := migrate.RunDesired(t.Context(), pool, migrate.DesiredRequest{
		Schema: schema, RefuseForeignKeys: true, Desired: parseDesired(t, `
CREATE TABLE orders (
    id bigint PRIMARY KEY,
    user_id bigint NOT NULL REFERENCES users (id)
);`),
	}, runOptions())
	require.NoError(t, err, "a refusal returns a nil error")
	assert.Equal(t, verdict.OutcomeRefused, res.Outcome)
	assert.Equal(t, verdict.ReasonForeignKeyRefused, res.Reason)
	assert.Equal(t, verdict.ClassProjectRule, res.Class)
	assert.Contains(t, res.Detail, "adds a foreign key, and this run refuses foreign keys")
	assert.Contains(t, res.Detail, "Remove the foreign key from the desired file")
	assert.NotContains(t, res.Detail, "has no safe path")
	assert.Empty(t, res.Verdicts, "no statement was attempted")
	assert.Zero(t, foreignKeysIn(t, pool, schema), "no foreign key was added")
}

// rowSecurityOrders is a desired orders file with row security that adds a
// column and declares a foreign key to users.
const rowSecurityOrders = `
CREATE TABLE orders (
    id bigint PRIMARY KEY,
    user_id bigint NOT NULL REFERENCES users (id),
    note text
);
ALTER TABLE orders ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_orders ON orders USING (user_id IS NOT NULL);`

// A file with row security that declares a foreign key is refused whole,
// through both of its run paths, before anything is planned: neither the
// key nor the column the file adds beside it reaches the table.
func TestRunRowSecurityRefuseForeignKeysRefusesTheFileWhole(t *testing.T) {
	const rowSecurity = `ALTER TABLE %[1]s.orders ENABLE ROW LEVEL SECURITY;
		CREATE POLICY own_orders ON %[1]s.orders USING (user_id IS NOT NULL);`
	requireUntouched := func(t *testing.T, pool *pgxpool.Pool, schema string) {
		t.Helper()
		assert.Zero(t, foreignKeysIn(t, pool, schema), "no foreign key was added")
		var hasNote bool
		require.NoError(t, pool.QueryRow(t.Context(), `SELECT EXISTS (SELECT 1 FROM information_schema.columns
			WHERE table_schema = $1 AND table_name = 'orders' AND column_name = 'note')`, schema).Scan(&hasNote))
		assert.False(t, hasNote, "the column the file adds beside the key did not run")
	}

	t.Run("desired run", func(t *testing.T) {
		pool, schema := refuseForeignKeysPool(t, rowSecurity)
		res, err := migrate.RunDesiredWithRowSecurity(t.Context(), pool, migrate.RowSecurityRequest{
			Schema: schema, Desired: parseRowSecurity(t, rowSecurityOrders), RefuseForeignKeys: true,
		}, runOptions())
		require.NoError(t, err, "a refusal returns a nil error")
		assert.Equal(t, verdict.OutcomeRefused, res.Outcome)
		assert.Equal(t, verdict.ReasonForeignKeyRefused, res.Reason)
		assert.Equal(t, verdict.ClassProjectRule, res.Class)
		assert.Contains(t, res.Detail, "Remove the foreign key from the file")
		requireUntouched(t, pool, schema)
	})

	t.Run("atomic run", func(t *testing.T) {
		pool, schema := refuseForeignKeysPool(t, rowSecurity)
		v, err := migrate.RunRowSecurity(t.Context(), pool, migrate.RowSecurityRequest{
			Schema: schema, Desired: parseRowSecurity(t, rowSecurityOrders), RefuseForeignKeys: true,
		}, runOptions())
		require.NoError(t, err, "a refusal returns a nil error")
		assert.Equal(t, verdict.OutcomeRefused, v.Outcome)
		assert.Equal(t, verdict.ReasonForeignKeyRefused, v.Reason)
		assert.Equal(t, verdict.ClassProjectRule, v.Class)
		assert.Contains(t, v.Detail, "Remove the foreign key from the file")
		requireUntouched(t, pool, schema)
	})
}
