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
	"github.com/block/pg-sprite/pkg/schemadiff"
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

// The capability row warns not to VALIDATE a per-partition copy of the key
// by name. On PostgreSQL 14 to 17 the copy is NOT VALID, and validating it
// checks every refund against that one partition, so refund 11, whose order
// is in orders_2027, is reported as a violation of the orders_2026 copy. On
// PostgreSQL 18 the copy is already validated and the statement does nothing.
func TestValidatingAPartitionCopyByNameChecksOnlyThatPartition(t *testing.T) {
	pool, schema := referencedOrders(t)
	st := parseOne(t, fmt.Sprintf(`
		ALTER TABLE %[1]s.refunds
		    ADD CONSTRAINT refunds_order_fk
		    FOREIGN KEY (order_id, day) REFERENCES %[1]s.orders (id, day)`, schema))
	_, err := migrate.Run(t.Context(), pool, st, runOptions())
	require.NoError(t, err)

	var quotedCopy string
	require.NoError(t, pool.QueryRow(t.Context(), `
		SELECT format('%I', c.conname)
		  FROM pg_constraint c
		  JOIN pg_constraint p ON p.oid = c.conparentid
		 WHERE p.conname = 'refunds_order_fk'
		   AND c.confrelid = format('%I.orders_2026', $1::text)::regclass`, schema).Scan(&quotedCopy))

	major, err := dbconn.ServerMajor(t.Context(), pool)
	require.NoError(t, err)
	_, err = pool.Exec(t.Context(), fmt.Sprintf(`ALTER TABLE %s.refunds VALIDATE CONSTRAINT %s`, schema, quotedCopy))
	if major >= 18 {
		require.NoError(t, err, "the copy is already validated")
		return
	}
	foreignKeyViolation(t, err)
}

// refundsWithOrderKey is the desired file that adds refunds_order_fk to
// refunds.
const refundsWithOrderKey = `CREATE TABLE refunds (
    id bigint NOT NULL,
    order_id bigint,
    day date,
    CONSTRAINT refunds_pkey PRIMARY KEY (id),
    CONSTRAINT refunds_order_fk FOREIGN KEY (order_id, day) REFERENCES orders (id, day)
);`

// wantDesiredKeySQL is the sequence the desired-state door runs for
// refundsWithOrderKey.
func wantDesiredKeySQL(schema string) []string {
	return []string{
		fmt.Sprintf(`ALTER TABLE %[1]s.refunds ADD CONSTRAINT refunds_order_fk FOREIGN KEY (order_id, day) REFERENCES %[1]s.orders (id, day) NOT VALID`, schema),
		fmt.Sprintf(`ALTER TABLE "%s"."refunds" VALIDATE CONSTRAINT "refunds_order_fk"`, schema),
	}
}

// requireConverged runs the desired file again and requires it to plan
// nothing. On PostgreSQL 14 to 17 the per-partition copies stay NOT VALID,
// so a planner that read them as the table's own keys would plan work here.
func requireConverged(t *testing.T, pool *pgxpool.Pool, req migrate.DesiredRequest) {
	t.Helper()
	again, err := migrate.RunDesired(t.Context(), pool, req, runOptions())
	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeExecuted, again.Outcome)
	assert.Empty(t, again.Plan.Statements, "the key already matches the desired file")
}

// The desired-state door plans the same sequence for a desired file that
// adds the key, and converges: running the file again plans nothing.
func TestRunDesiredAddsAForeignKeyThatReferencesAPartitionedTable(t *testing.T) {
	pool, schema := referencedOrders(t)
	req := migrate.DesiredRequest{Schema: schema, Desired: parseDesired(t, refundsWithOrderKey)}

	res, err := migrate.RunDesired(t.Context(), pool, req, runOptions())
	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeExecuted, res.Outcome)
	require.Len(t, res.Verdicts, 1)
	assert.Equal(t, wantDesiredKeySQL(schema), res.Verdicts[0].ExecutedSQL)
	assert.Equal(t, wantPartitionCopies(t, pool, schema), partitionCopiesValidated(t, pool, schema))
	requireConverged(t, pool, req)
	requireEnforcedAcrossTheTree(t, pool, schema)
}

// A refund whose order no partition holds fails the VALIDATE: the run fails
// with the server's foreign key violation and leaves the key NOT VALID and
// enforced. Once the refund is removed, the same desired file plans only the
// VALIDATE of the parent's key, not of its per-partition copies, and
// converges.
func TestRunDesiredRepairsAFailedValidationOfAForeignKeyThatReferencesAPartitionedTable(t *testing.T) {
	pool, schema := referencedOrders(t)
	_, err := pool.Exec(t.Context(), fmt.Sprintf(`INSERT INTO %s.refunds VALUES (15, 99, '2026-05-01')`, schema))
	require.NoError(t, err)
	req := migrate.DesiredRequest{Schema: schema, Desired: parseDesired(t, refundsWithOrderKey)}

	res, err := migrate.RunDesired(t.Context(), pool, req, runOptions())
	foreignKeyViolation(t, err)
	assert.Equal(t, verdict.OutcomeFailed, res.Outcome, "the orphan refund fails the validation")
	var validated bool
	require.NoError(t, pool.QueryRow(t.Context(), `
		SELECT convalidated FROM pg_constraint
		 WHERE conname = 'refunds_order_fk' AND conrelid = format('%I.refunds', $1::text)::regclass`,
		schema).Scan(&validated))
	assert.False(t, validated, "the key's NOT VALID step committed")
	_, err = pool.Exec(t.Context(), fmt.Sprintf(`INSERT INTO %s.refunds VALUES (16, 98, '2026-05-01')`, schema))
	foreignKeyViolation(t, err)

	_, err = pool.Exec(t.Context(), fmt.Sprintf(`DELETE FROM %s.refunds WHERE id = 15`, schema))
	require.NoError(t, err)
	res, err = migrate.RunDesired(t.Context(), pool, req, runOptions())
	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeExecuted, res.Outcome, res.Detail)
	require.Len(t, res.Plan.Statements, 1, "the retry is the one VALIDATE")
	assert.Equal(t, schemadiff.ChangeValidateForeignKey, res.Plan.Statements[0].Kind)
	assert.Equal(t, fmt.Sprintf(`ALTER TABLE %s.refunds VALIDATE CONSTRAINT refunds_order_fk`, schema), res.Plan.Statements[0].SQL)
	requireConverged(t, pool, req)
	requireEnforcedAcrossTheTree(t, pool, schema)
}

// A referenced table with a sub-partitioned partition: PostgreSQL copies the
// key onto orders_2029 and again onto its partition orders_2029_h1. The same
// sequence runs, the key is enforced on the leaf, and the desired file
// converges, since the copies at both levels are not the table's own keys.
func TestRunDesiredAddsAForeignKeyThatReferencesASubPartitionedTable(t *testing.T) {
	pool, schema := referencedOrders(t)
	_, err := pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %[1]s.orders_2029 PARTITION OF %[1]s.orders
		    FOR VALUES FROM ('2029-01-01') TO ('2030-01-01')
		    PARTITION BY RANGE (day);
		CREATE TABLE %[1]s.orders_2029_h1 PARTITION OF %[1]s.orders_2029
		    FOR VALUES FROM ('2029-01-01') TO ('2029-07-01');
		INSERT INTO %[1]s.orders VALUES (5, '2029-02-01');
		INSERT INTO %[1]s.refunds VALUES (15, 5, '2029-02-01')`, schema))
	require.NoError(t, err)
	req := migrate.DesiredRequest{Schema: schema, Desired: parseDesired(t, refundsWithOrderKey)}

	res, err := migrate.RunDesired(t.Context(), pool, req, runOptions())
	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeExecuted, res.Outcome)
	require.Len(t, res.Verdicts, 1)
	assert.Equal(t, wantDesiredKeySQL(schema), res.Verdicts[0].ExecutedSQL)
	requireConverged(t, pool, req)

	_, err = pool.Exec(t.Context(), fmt.Sprintf(`DELETE FROM %s.orders_2029_h1 WHERE id = 5`, schema))
	foreignKeyViolation(t, err)
	requireEnforcedAcrossTheTree(t, pool, schema)
}
