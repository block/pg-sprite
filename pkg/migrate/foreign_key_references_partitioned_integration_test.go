package migrate_test

import (
	"errors"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/migrate"
	"github.com/block/pg-sprite/pkg/verdict"
)

// referencedOrders creates orders partitioned by day into orders_2026 and
// orders_2027, with one order in each, and the plain table refunds, whose
// rows reference an order in each partition and one references none. It
// returns the pool and the schema.
func referencedOrders(t *testing.T) (*pgxpool.Pool, string) {
	t.Helper()
	url := testutil.NewDatabase(t, testutil.StartPostgres(t))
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
		CREATE TABLE %[1]s.orders_2027 PARTITION OF %[1]s.orders
		    FOR VALUES FROM ('2027-01-01') TO ('2028-01-01');
		INSERT INTO %[1]s.orders VALUES (1, '2026-02-01'), (2, '2027-02-01');
		CREATE TABLE %[1]s.refunds (
		    id       bigint PRIMARY KEY,
		    order_id bigint,
		    day      date
		);
		INSERT INTO %[1]s.refunds VALUES
		    (10, 1, '2026-02-01'),
		    (11, 2, '2027-02-01'),
		    (12, NULL, NULL)`, schema))
	require.NoError(t, err)
	return pool, schema
}

// foreignKeyViolation requires err to be PostgreSQL's foreign key violation.
func foreignKeyViolation(t *testing.T, err error) {
	t.Helper()
	pgErr, ok := errors.AsType[*pgconn.PgError](err)
	require.True(t, ok, "want a foreign key violation, got %v", err)
	assert.Equal(t, "23503", pgErr.Code)
}

// requireEnforcedAcrossTheTree checks refunds_order_fk where PostgreSQL
// enforces it: a refund naming an order no partition holds is refused, an
// order a refund references cannot be deleted from either partition, and a
// partition created after the key, which PostgreSQL gives the key too,
// cannot lose a referenced order either. It also reads the parent's key,
// which must be validated.
func requireEnforcedAcrossTheTree(t *testing.T, pool *pgxpool.Pool, schema string) {
	t.Helper()
	var validated bool
	require.NoError(t, pool.QueryRow(t.Context(), `
		SELECT convalidated FROM pg_constraint
		 WHERE conname = 'refunds_order_fk' AND conrelid = format('%I.refunds', $1::text)::regclass`,
		schema).Scan(&validated))
	assert.True(t, validated, "the parent's foreign key is validated")

	_, err := pool.Exec(t.Context(), fmt.Sprintf(`INSERT INTO %s.refunds VALUES (13, 3, '2026-03-01')`, schema))
	foreignKeyViolation(t, err)
	for _, order := range []string{`(1, '2026-02-01')`, `(2, '2027-02-01')`} {
		_, err = pool.Exec(t.Context(), fmt.Sprintf(`DELETE FROM %s.orders WHERE (id, day) = %s`, schema, order))
		foreignKeyViolation(t, err)
	}
	_, err = pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %[1]s.orders_2028 PARTITION OF %[1]s.orders
		    FOR VALUES FROM ('2028-01-01') TO ('2029-01-01');
		INSERT INTO %[1]s.orders VALUES (4, '2028-02-01');
		INSERT INTO %[1]s.refunds VALUES (14, 4, '2028-02-01')`, schema))
	require.NoError(t, err)
	_, err = pool.Exec(t.Context(), fmt.Sprintf(`DELETE FROM %s.orders WHERE id = 4`, schema))
	foreignKeyViolation(t, err)
}

// partitionCopiesValidated reports, for each partition the key was added
// over, whether PostgreSQL marks its per-partition copy of refunds_order_fk
// validated. PostgreSQL 14 to 17 leave those copies unvalidated after the
// NOT VALID then VALIDATE sequence, though the parent's key is validated and
// enforced; PostgreSQL 18 validates them with it.
func partitionCopiesValidated(t *testing.T, pool *pgxpool.Pool, schema string) map[string]bool {
	t.Helper()
	rows, err := pool.Query(t.Context(), `
		SELECT c.confrelid::regclass::text, c.convalidated
		  FROM pg_constraint c
		  JOIN pg_constraint p ON p.oid = c.conparentid
		 WHERE p.conname = 'refunds_order_fk'
		   AND p.conrelid = format('%I.refunds', $1::text)::regclass`, schema)
	require.NoError(t, err)
	defer rows.Close()
	copies := map[string]bool{}
	for rows.Next() {
		var partition string
		var validated bool
		require.NoError(t, rows.Scan(&partition, &validated))
		copies[partition] = validated
	}
	require.NoError(t, rows.Err())
	return copies
}

// wantPartitionCopies is what partitionCopiesValidated reads after the
// sequence on this server.
func wantPartitionCopies(t *testing.T, pool *pgxpool.Pool, schema string) map[string]bool {
	t.Helper()
	major, err := dbconn.ServerMajor(t.Context(), pool)
	require.NoError(t, err)
	validated := major >= 18
	return map[string]bool{
		schema + ".orders_2026": validated,
		schema + ".orders_2027": validated,
	}
}

// A foreign key from a plain table to a partitioned table runs as the
// ordinary online sequence, ADD ... NOT VALID then VALIDATE: the referencing
// table is plain, so nothing needs the partitioned foreign key build. The
// VALIDATE checks the refunds against the whole partitioned table, so rows
// referencing orders in different partitions validate, and the key is
// enforced on every partition, one created afterwards included.
func TestRunAddsAForeignKeyThatReferencesAPartitionedTable(t *testing.T) {
	pool, schema := referencedOrders(t)
	st := parseOne(t, fmt.Sprintf(`
		ALTER TABLE %[1]s.refunds
		    ADD CONSTRAINT refunds_order_fk
		    FOREIGN KEY (order_id, day) REFERENCES %[1]s.orders (id, day)`, schema))

	v, err := migrate.Run(t.Context(), pool, st, runOptions())
	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeExecuted, v.Outcome)
	assert.Equal(t, []string{
		fmt.Sprintf(`ALTER TABLE %[1]s.refunds ADD CONSTRAINT refunds_order_fk FOREIGN KEY (order_id, day) REFERENCES %[1]s.orders (id, day) NOT VALID`, schema),
		fmt.Sprintf(`ALTER TABLE "%s"."refunds" VALIDATE CONSTRAINT "refunds_order_fk"`, schema),
	}, v.ExecutedSQL)
	assert.Equal(t, wantPartitionCopies(t, pool, schema), partitionCopiesValidated(t, pool, schema))
	requireEnforcedAcrossTheTree(t, pool, schema)
}

// The desired-state door plans the same sequence for a desired file that
// adds the key, and converges: a plan derived again afterwards is empty.
func TestRunDesiredAddsAForeignKeyThatReferencesAPartitionedTable(t *testing.T) {
	pool, schema := referencedOrders(t)
	desired := parseDesired(t, `CREATE TABLE refunds (
    id bigint NOT NULL,
    order_id bigint,
    day date,
    CONSTRAINT refunds_pkey PRIMARY KEY (id),
    CONSTRAINT refunds_order_fk FOREIGN KEY (order_id, day) REFERENCES orders (id, day)
);`)

	res, err := migrate.RunDesired(t.Context(), pool, migrate.DesiredRequest{Schema: schema, Desired: desired}, runOptions())
	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeExecuted, res.Outcome)
	require.Len(t, res.Verdicts, 1)
	assert.Len(t, res.Verdicts[0].ExecutedSQL, 2, "NOT VALID, then VALIDATE")
	assert.Equal(t, wantPartitionCopies(t, pool, schema), partitionCopiesValidated(t, pool, schema))
	requireEnforcedAcrossTheTree(t, pool, schema)
}
