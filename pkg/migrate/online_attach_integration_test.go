package migrate_test

import (
	"errors"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/migrate"
	"github.com/block/pg-sprite/pkg/verdict"
)

// These tests run an ATTACH PARTITION through migrate.Run: it runs as the
// online attach rather than ending rewrite-required, and --force keeps its
// meaning of the blocking ATTACH as written.

// ordersToAttach is a range-partitioned orders table with a primary key, an
// index, and a CHECK, and orders_2027, which has the same columns, every one
// nullable, none of the parent's indexes or constraints, and rows inside the
// 2027 bound.
const ordersToAttach = `
	CREATE TABLE %[1]s.orders (
	    id    bigint NOT NULL,
	    day   date NOT NULL,
	    total int,
	    CONSTRAINT orders_pkey PRIMARY KEY (id, day),
	    CONSTRAINT orders_total_check CHECK (total >= 0)
	) PARTITION BY RANGE (day);
	CREATE INDEX orders_total_idx ON %[1]s.orders (total);
	CREATE TABLE %[1]s.orders_2026 PARTITION OF %[1]s.orders
	    FOR VALUES FROM ('2026-01-01') TO ('2027-01-01');
	CREATE TABLE %[1]s.orders_2027 (
	    id    bigint,
	    day   date,
	    total int
	);
	INSERT INTO %[1]s.orders_2027 (id, day, total)
	SELECT g, DATE '2027-01-01' + (g %% 365), g %% 50
	  FROM generate_series(1, 300) g`

// attachOrders2027 attaches orders_2027, spelled unqualified, as an author
// would beside the qualified parent.
const attachOrders2027 = `
	ALTER TABLE %[1]s.orders
	    ATTACH PARTITION orders_2027
	    FOR VALUES FROM ('2027-01-01') TO ('2028-01-01')`

// withAttachServer runs the subtests against one server, each in a schema of
// its own with ordersToAttach created, and passes the pool, the options the
// online attach needs, and the schema.
func withAttachServer(t *testing.T, run func(t *testing.T, newSchema func(t *testing.T) (*pgxpool.Pool, migrate.Options, string))) {
	t.Helper()
	url := testutil.StartPostgres(t)
	pool, err := dbconn.NewPool(t.Context(), dbconn.Config{URL: url})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	run(t, func(t *testing.T) (*pgxpool.Pool, migrate.Options, string) {
		t.Helper()
		schema := testutil.NewSchema(t, pool)
		_, err := pool.Exec(t.Context(), fmt.Sprintf(ordersToAttach, schema))
		require.NoError(t, err)
		opts := runOptions()
		opts.Connection = dbconn.Config{URL: url}
		return pool, opts, schema
	})
}

// partitionBoundOf is the table's FOR VALUES clause, empty when it is not a
// partition.
func partitionBoundOf(t *testing.T, pool *pgxpool.Pool, schema, table string) string {
	t.Helper()
	var bound string
	require.NoError(t, pool.QueryRow(t.Context(),
		`SELECT COALESCE(pg_get_expr(relpartbound, oid), '') FROM pg_class WHERE oid = $1::regclass`,
		pgx.Identifier{schema, table}.Sanitize()).Scan(&bound))
	return bound
}

// constraintsOn counts the table's constraints other than not-null ones.
func constraintsOn(t *testing.T, pool *pgxpool.Pool, schema, table string) int {
	t.Helper()
	var n int
	require.NoError(t, pool.QueryRow(t.Context(),
		`SELECT count(*) FROM pg_constraint WHERE conrelid = $1::regclass AND contype <> 'n'`,
		pgx.Identifier{schema, table}.Sanitize()).Scan(&n))
	return n
}

func TestRunAttachesAPartitionOnline(t *testing.T) {
	withAttachServer(t, func(t *testing.T, newSchema func(t *testing.T) (*pgxpool.Pool, migrate.Options, string)) {
		// The planner marks the ATTACH rewrite-required, since as written it
		// scans orders_2027 and builds the parent's indexes under ACCESS
		// EXCLUSIVE. Run sends it to the online attach instead: orders_2027
		// is attached with the parent's key, CHECK, and index, the proof
		// CHECKs are gone, and nothing was forced.
		t.Run("runs as the online attach", func(t *testing.T) {
			pool, opts, schema := newSchema(t)

			v, err := migrate.Run(t.Context(), pool, parseOne(t, fmt.Sprintf(attachOrders2027, schema)), opts)
			require.NoError(t, err)
			assert.Equal(t, verdict.OutcomeExecuted, v.Outcome)
			assert.Equal(t, schema+".orders", v.Table)
			assert.False(t, v.Forced)
			assert.Equal(t, &verdict.AttachScans{Table: "skipped", DefaultPartition: "no-default-partition"}, v.AttachScans)
			assert.Equal(t, "FOR VALUES FROM ('2027-01-01') TO ('2028-01-01')", partitionBoundOf(t, pool, schema, "orders_2027"))
			// The parent's key and CHECK; no proof CHECK is left.
			assert.Equal(t, 2, constraintsOn(t, pool, schema, "orders_2027"))

			// The same statement again finds the table attached and changes
			// nothing: it runs no ATTACH, so it reports no scan.
			again, err := migrate.Run(t.Context(), pool, parseOne(t, fmt.Sprintf(attachOrders2027, schema)), opts)
			require.NoError(t, err)
			assert.Equal(t, verdict.OutcomeExecuted, again.Outcome)
			assert.Nil(t, again.AttachScans)
			assert.Equal(t, 2, constraintsOn(t, pool, schema, "orders_2027"))
		})

		// The DEFAULT partition's proof would refuse writes inside the new
		// bound until the attach, which the engine never accepts on the
		// operator's behalf: a refusal, by design, with nothing added to
		// orders_2027, whose detail names the acknowledgement.
		t.Run("refuses a parent with a DEFAULT partition", func(t *testing.T) {
			pool, opts, schema := newSchema(t)
			_, err := pool.Exec(t.Context(), fmt.Sprintf(`
				CREATE TABLE %[1]s.orders_default PARTITION OF %[1]s.orders DEFAULT`, schema))
			require.NoError(t, err)

			v, err := migrate.Run(t.Context(), pool, parseOne(t, fmt.Sprintf(attachOrders2027, schema)), opts)
			require.NoError(t, err)
			assert.Equal(t, verdict.OutcomeRefused, v.Outcome)
			assert.Equal(t, verdict.ReasonUnsupportedStatement, v.Reason)
			assert.Equal(t, verdict.ClassByDesign, v.Class)
			assert.Equal(t, verdict.CauseDefaultWriteWindow, v.Cause)
			assert.Contains(t, v.Detail, "--accept-default-write-window "+schema+".orders")
			assert.Empty(t, partitionBoundOf(t, pool, schema, "orders_2027"))
			assert.Zero(t, constraintsOn(t, pool, schema, "orders_2027"))
		})

		// With the window accepted, the attach runs beside the DEFAULT
		// partition: the DEFAULT partition's row outside the bound stays
		// there, orders_2027 is attached, and no proof CHECK is left on
		// either table.
		t.Run("runs beside a DEFAULT partition once the window is accepted", func(t *testing.T) {
			pool, opts, schema := newSchema(t)
			_, err := pool.Exec(t.Context(), fmt.Sprintf(`
				CREATE TABLE %[1]s.orders_default PARTITION OF %[1]s.orders DEFAULT;
				INSERT INTO %[1]s.orders (id, day, total) VALUES (1, '2030-06-01', 5)`, schema))
			require.NoError(t, err)
			opts.AcceptDefaultWriteWindow = schema + ".orders"

			v, err := migrate.Run(t.Context(), pool, parseOne(t, fmt.Sprintf(attachOrders2027, schema)), opts)
			require.NoError(t, err)
			assert.Equal(t, verdict.OutcomeExecuted, v.Outcome, v.Detail)
			assert.Equal(t, &verdict.AttachScans{Table: "skipped", DefaultPartition: "skipped"}, v.AttachScans)
			assert.Equal(t, "FOR VALUES FROM ('2027-01-01') TO ('2028-01-01')", partitionBoundOf(t, pool, schema, "orders_2027"))
			assert.Equal(t, 2, constraintsOn(t, pool, schema, "orders_2027"), "the parent's key and CHECK, and no proof")
			assert.Equal(t, 2, constraintsOn(t, pool, schema, "orders_default"), "the parent's key and CHECK, and no proof")
		})

		// The acknowledgement names the partitioned table the statement
		// attaches to; one naming the partition is a usage error, and
		// nothing runs.
		t.Run("refuses an acknowledgement that names another table", func(t *testing.T) {
			pool, opts, schema := newSchema(t)
			opts.AcceptDefaultWriteWindow = schema + ".orders_2027"

			_, err := migrate.Run(t.Context(), pool, parseOne(t, fmt.Sprintf(attachOrders2027, schema)), opts)
			require.ErrorIs(t, err, migrate.ErrAcceptDefaultWriteWindowMismatch)
			mismatch, ok := errors.AsType[*migrate.AcknowledgementMismatchError](err)
			require.True(t, ok)
			assert.Equal(t, schema+".orders", mismatch.Table)
			assert.Empty(t, partitionBoundOf(t, pool, schema, "orders_2027"))
			assert.Zero(t, constraintsOn(t, pool, schema, "orders_2027"))
		})

		// A table that is not there is the operator's to fix, not the
		// engine's: an environmental refusal.
		t.Run("refuses a table that does not exist", func(t *testing.T) {
			pool, opts, schema := newSchema(t)

			v, err := migrate.Run(t.Context(), pool, parseOne(t, fmt.Sprintf(`
				ALTER TABLE %[1]s.orders
				    ATTACH PARTITION orders_2028
				    FOR VALUES FROM ('2028-01-01') TO ('2029-01-01')`, schema)), opts)
			require.NoError(t, err)
			assert.Equal(t, verdict.OutcomeRefused, v.Outcome)
			assert.Equal(t, verdict.ReasonUnsupportedStatement, v.Reason)
			assert.Equal(t, verdict.ClassEnvironmental, v.Class)
		})

		// A partitioned table to attach that a parent key cannot be given is
		// refused by design, by the dry run's admission and by the run,
		// before the table gets anything: orders has PRIMARY KEY (id, day),
		// and orders_2027 is partitioned by total, which the key does not
		// contain, so PostgreSQL could never build the key on it.
		t.Run("refuses a partitioned table a parent key cannot cover", func(t *testing.T) {
			pool, opts, schema := newSchema(t)
			_, err := pool.Exec(t.Context(), fmt.Sprintf(`
				DROP TABLE %[1]s.orders_2027;
				CREATE TABLE %[1]s.orders_2027 (
				    id    bigint,
				    day   date,
				    total int
				) PARTITION BY RANGE (total);
				CREATE TABLE %[1]s.orders_2027_all PARTITION OF %[1]s.orders_2027 DEFAULT`, schema))
			require.NoError(t, err)
			attach := fmt.Sprintf(attachOrders2027, schema)

			dry, refused, _, err := migrate.AdmitOnlineAttachCatalog(t.Context(), pool, parseOne(t, attach), schema, []string{attach}, false)
			require.NoError(t, err)
			require.True(t, refused)
			assert.Equal(t, verdict.OutcomeRefused, dry.Outcome)
			assert.Equal(t, verdict.ReasonUnsupportedStatement, dry.Reason)
			assert.Equal(t, verdict.ClassByDesign, dry.Class)

			v, err := migrate.Run(t.Context(), pool, parseOne(t, attach), opts)
			require.NoError(t, err)
			assert.Equal(t, verdict.OutcomeRefused, v.Outcome, v.Detail)
			assert.Equal(t, verdict.ReasonUnsupportedStatement, v.Reason)
			assert.Equal(t, verdict.ClassByDesign, v.Class)
			assert.Equal(t, dry.Detail, v.Detail, "the dry run and the run refuse alike")
			assert.Empty(t, partitionBoundOf(t, pool, schema, "orders_2027"))
			assert.Zero(t, constraintsOn(t, pool, schema, "orders_2027"), "nothing was added")
		})

		// A parent key the attach cannot give the table is refused as a
		// capability boundary, by the dry run's admission and by the run,
		// before the table gets anything: the DEFERRABLE key checks
		// uniqueness only at commit, and the key the attach builds is
		// checked at once.
		t.Run("refuses a parent key the attach cannot give the table", func(t *testing.T) {
			pool, opts, schema := newSchema(t)
			_, err := pool.Exec(t.Context(), fmt.Sprintf(`
				ALTER TABLE %[1]s.orders
				    ADD CONSTRAINT orders_id_day_total_key UNIQUE (id, day, total) DEFERRABLE`, schema))
			require.NoError(t, err)
			attach := fmt.Sprintf(attachOrders2027, schema)

			dry, refused, _, err := migrate.AdmitOnlineAttachCatalog(t.Context(), pool, parseOne(t, attach), schema, []string{attach}, false)
			require.NoError(t, err)
			require.True(t, refused)
			assert.Equal(t, verdict.OutcomeRefused, dry.Outcome)
			assert.Equal(t, verdict.ReasonUnsupportedStatement, dry.Reason)
			assert.Equal(t, verdict.ClassCapabilityBoundary, dry.Class)

			v, err := migrate.Run(t.Context(), pool, parseOne(t, attach), opts)
			require.NoError(t, err)
			assert.Equal(t, verdict.OutcomeRefused, v.Outcome, v.Detail)
			assert.Equal(t, verdict.ReasonUnsupportedStatement, v.Reason)
			assert.Equal(t, verdict.ClassCapabilityBoundary, v.Class)
			assert.Equal(t, dry.Detail, v.Detail, "the dry run and the run refuse alike")
			assert.Empty(t, partitionBoundOf(t, pool, schema, "orders_2027"))
			assert.Zero(t, constraintsOn(t, pool, schema, "orders_2027"), "nothing was added")
		})

		// A row outside the bound fails the table's proof: a failed verdict
		// whose code says the rows need correcting, the proof left NOT VALID
		// on the table, and the table not attached.
		t.Run("fails on a row outside the bound", func(t *testing.T) {
			pool, opts, schema := newSchema(t)
			_, err := pool.Exec(t.Context(), fmt.Sprintf(`
				INSERT INTO %[1]s.orders_2027 (id, day, total) VALUES (1000, '2029-06-01', 1)`, schema))
			require.NoError(t, err)

			v, err := migrate.Run(t.Context(), pool, parseOne(t, fmt.Sprintf(attachOrders2027, schema)), opts)
			require.Error(t, err)
			assert.Equal(t, verdict.OutcomeFailed, v.Outcome)
			assert.Equal(t, string(executor.CodeDataFault), v.Code)
			assert.Empty(t, partitionBoundOf(t, pool, schema, "orders_2027"))
			assert.Equal(t, 1, constraintsOn(t, pool, schema, "orders_2027"), "the bound proof, NOT VALID")
		})

		// --force keeps its meaning: the blocking ATTACH as written, recorded
		// as forced, which scans orders_2027 and builds the parent's indexes
		// itself. PostgreSQL refuses it unless the table already has the
		// parent's CHECK and NOT NULL key columns, which the online attach
		// would have given it.
		t.Run("force runs the blocking attach as written", func(t *testing.T) {
			pool, opts, schema := newSchema(t)
			_, err := pool.Exec(t.Context(), fmt.Sprintf(`
				ALTER TABLE %[1]s.orders_2027
				    ALTER COLUMN id SET NOT NULL,
				    ALTER COLUMN day SET NOT NULL,
				    ADD CONSTRAINT orders_total_check CHECK (total >= 0)`, schema))
			require.NoError(t, err)
			opts.Force = schema + ".orders"

			v, err := migrate.Run(t.Context(), pool, parseOne(t, fmt.Sprintf(attachOrders2027, schema)), opts)
			require.NoError(t, err)
			assert.True(t, v.Forced)
			assert.Equal(t, "FOR VALUES FROM ('2027-01-01') TO ('2028-01-01')", partitionBoundOf(t, pool, schema, "orders_2027"))
		})

		// A DEFAULT bound runs as the online attach too: orders_2027 holds no
		// row of orders_2026's bound, which its proof shows before the
		// attach, so it is attached as the DEFAULT partition.
		t.Run("runs a DEFAULT bound online", func(t *testing.T) {
			pool, opts, schema := newSchema(t)

			v, err := migrate.Run(t.Context(), pool, parseOne(t, fmt.Sprintf(`
				ALTER TABLE %[1]s.orders ATTACH PARTITION orders_2027 DEFAULT`, schema)), opts)
			require.NoError(t, err)
			assert.Equal(t, verdict.OutcomeExecuted, v.Outcome, v.Detail)
			assert.Equal(t, "DEFAULT", partitionBoundOf(t, pool, schema, "orders_2027"))
		})

		// The parent's foreign key references accounts, partitioned in two.
		// The online attach gives orders_2027 that key, validated against
		// rows in both partitions of accounts, and the ATTACH adopts it, so
		// orders_2027 ends with one foreign key to accounts, attached to the
		// parent's, beside PostgreSQL's own copies for accounts' partitions.
		t.Run("runs under a foreign key to a partitioned table", func(t *testing.T) {
			pool, opts, schema := newSchema(t)
			_, err := pool.Exec(t.Context(), fmt.Sprintf(`
				CREATE TABLE %[1]s.accounts (
				    id bigint PRIMARY KEY
				) PARTITION BY RANGE (id);
				CREATE TABLE %[1]s.accounts_low PARTITION OF %[1]s.accounts
				    FOR VALUES FROM (0) TO (100);
				CREATE TABLE %[1]s.accounts_high PARTITION OF %[1]s.accounts
				    FOR VALUES FROM (100) TO (1000);
				INSERT INTO %[1]s.accounts SELECT g FROM generate_series(1, 999) g;
				ALTER TABLE %[1]s.orders
				    ADD COLUMN account_id bigint
				    CONSTRAINT orders_account_fk REFERENCES %[1]s.accounts (id);
				ALTER TABLE %[1]s.orders_2027 ADD COLUMN account_id bigint;
				UPDATE %[1]s.orders_2027 SET account_id = id * 3`, schema))
			require.NoError(t, err)

			v, err := migrate.Run(t.Context(), pool, parseOne(t, fmt.Sprintf(attachOrders2027, schema)), opts)
			require.NoError(t, err)
			assert.Equal(t, verdict.OutcomeExecuted, v.Outcome, v.Detail)
			assert.Equal(t, "FOR VALUES FROM ('2027-01-01') TO ('2028-01-01')", partitionBoundOf(t, pool, schema, "orders_2027"))
			var adopted int
			require.NoError(t, pool.QueryRow(t.Context(), `
				SELECT count(*)
				  FROM pg_constraint k
				  JOIN pg_constraint parent ON parent.oid = k.conparentid
				 WHERE k.conrelid = $1::regclass
				   AND k.contype = 'f'
				   AND k.confrelid = $2::regclass
				   AND parent.conname = 'orders_account_fk'`,
				pgx.Identifier{schema, "orders_2027"}.Sanitize(), pgx.Identifier{schema, "accounts"}.Sanitize()).Scan(&adopted))
			assert.Equal(t, 1, adopted, "orders_2027's one foreign key to accounts is attached to the parent's")
		})
	})
}
