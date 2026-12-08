package migrate

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/copier"
	"github.com/block/pg-sprite/pkg/dbconn"
	"github.com/block/pg-sprite/pkg/preflight"
	"github.com/block/pg-sprite/pkg/schemachange"
	"github.com/block/pg-sprite/pkg/statement"
	"github.com/block/pg-sprite/pkg/verdict"
)

// irreversibleScenario is one registry entry's statement against the orders
// table, with the options that set every other gate open so the entry's own
// acknowledgement decides the outcome.
type irreversibleScenario struct {
	// sql is the statement, with {schema} standing for the table's schema.
	sql string
	// options returns the run's policy with the entry's acknowledgement set
	// to ack (empty for none); table names the orders table, for the
	// acknowledgements the statement also needs but the entry is not about.
	options func(cfg dbconn.Config, table, ack string) Options
	// cause is the verdict.Cause the refusal carries when ack is missing:
	// CauseNone for a gate that refuses on the statement alone, and the
	// gate's own cause where one stands behind the registry reason. Pinning
	// it keeps the subtest on the entry's gate, not on an earlier one that
	// refuses under the same reason.
	cause verdict.Cause
	// mismatch asserts the usage error is the entry's own acknowledgement
	// check rejecting the other table, not any error from elsewhere.
	mismatch func(t *testing.T, err error)
	// leftover marks an entry whose refusal needs a stopped run's leftover
	// to protect: the scenario plants a shadow no checkpoint records, and
	// without the acknowledgement the run is refused and leaves it standing.
	leftover bool
	// partitionedOrders builds the orders table partitioned by range of id,
	// for an entry whose statement needs a partition to act on.
	partitionedOrders bool
	// partitionedEvents marks an entry whose statement targets the
	// partitioned events table, which the scenario creates beside the
	// orders table (two partitions, the index events_kind_idx on the
	// parent), and whose index tree must still stand after the refusal.
	partitionedEvents bool
	// setup is SQL, with {schema} standing for the table's schema, run on
	// the fixture before the scenario, for an entry whose statement needs a
	// table shape the fixture does not build.
	setup string
}

// newPartitionedEvents creates the range-partitioned events table with
// two partitions and the index events_kind_idx on the parent.
func newPartitionedEvents(t *testing.T, pool *pgxpool.Pool, schema string) {
	t.Helper()
	for _, sql := range []string{
		`CREATE TABLE {schema}.events (id bigint NOT NULL, kind text NOT NULL, created_at date NOT NULL) PARTITION BY RANGE (created_at)`,
		`CREATE TABLE {schema}.events_2026_10 PARTITION OF {schema}.events FOR VALUES FROM ('2026-10-01') TO ('2026-11-01')`,
		`CREATE TABLE {schema}.events_2026_11 PARTITION OF {schema}.events FOR VALUES FROM ('2026-11-01') TO ('2026-12-01')`,
		`CREATE INDEX events_kind_idx ON {schema}.events (kind)`,
	} {
		_, err := pool.Exec(t.Context(), strings.ReplaceAll(sql, "{schema}", schema))
		require.NoError(t, err)
	}
}

// assertEventsIndexTreeStands requires the parent index and both partition
// indexes of the events table to still exist.
func assertEventsIndexTreeStands(t *testing.T, pool *pgxpool.Pool, schema string) {
	t.Helper()
	var n int
	require.NoError(t, pool.QueryRow(t.Context(),
		`SELECT count(*) FROM pg_indexes WHERE schemaname = $1 AND tablename LIKE 'events%' AND indexdef LIKE '%(kind)'`,
		schema).Scan(&n))
	assert.Equal(t, 3, n, "the parent index and both partition indexes still stand")
}

// mismatchIs pins a mismatched acknowledgement's usage error to its
// sentinel, the typed error an embedder branches on.
func mismatchIs(want error) func(*testing.T, error) {
	return func(t *testing.T, err error) { assert.ErrorIs(t, err, want) }
}

// irreversibleScenarios maps every registry key to its scenario. Each SQL
// statement, run with its acknowledgement naming the table, would discard
// what the entry's loss names.
func irreversibleScenarios() map[string]irreversibleScenario {
	allowDestructive := func(_ dbconn.Config, _, ack string) Options {
		opts := DefaultOptions()
		opts.AllowDestructive = ack
		return opts
	}
	// The route is opened: closed, every copy-and-swap statement is refused
	// under ReasonCopyAndSwapRefused with CauseCopyAndSwapNotEnabled before
	// the entry's own gate runs, and its scenario would pass without
	// exercising the acknowledgement it pins.
	copySwap := func(cfg dbconn.Config) Options {
		opts := DefaultOptions()
		opts.CopySwap = CopySwapOptions{Enabled: true, Connection: cfg, FreeDiskBytes: testutil.UnlimitedDisk}
		return opts
	}
	return map[string]irreversibleScenario{
		"shape: " + statement.Op{Kind: statement.OpDropColumn}.Describe(): {
			sql:      `ALTER TABLE {schema}.orders DROP COLUMN note`,
			options:  allowDestructive,
			mismatch: mismatchIs(ErrAllowDestructiveMismatch),
		},
		"shape: " + statement.Op{Kind: statement.OpDropConstraint}.Describe(): {
			sql:      `ALTER TABLE {schema}.orders DROP CONSTRAINT orders_qty_positive`,
			options:  allowDestructive,
			mismatch: mismatchIs(ErrAllowDestructiveMismatch),
		},
		"shape: " + statement.Op{Kind: statement.OpDropNotNull}.Describe(): {
			sql:      `ALTER TABLE {schema}.orders ALTER COLUMN note DROP NOT NULL`,
			options:  allowDestructive,
			mismatch: mismatchIs(ErrAllowDestructiveMismatch),
		},
		// The detached partition's rows leave the table.
		"shape: " + statement.Op{Kind: statement.OpDetachPartition}.Describe(): {
			sql:               `ALTER TABLE {schema}.orders DETACH PARTITION {schema}.orders_low`,
			options:           allowDestructive,
			mismatch:          mismatchIs(ErrAllowDestructiveMismatch),
			partitionedOrders: true,
		},
		// The blocking drop is accepted, so only the loss is left to
		// acknowledge.
		"shape: " + statement.Op{Kind: statement.OpDropIndex}.Describe(): {
			sql: `DROP INDEX {schema}.orders_qty_idx`,
			options: func(_ dbconn.Config, table, ack string) Options {
				opts := DefaultOptions()
				opts.AcceptBlocking = table
				opts.AllowDestructive = ack
				return opts
			},
			mismatch: mismatchIs(ErrAllowDestructiveMismatch),
		},
		// The loss is acknowledged, so only the lock is left to accept.
		"blocking DROP INDEX": {
			sql: `DROP INDEX {schema}.orders_qty_idx`,
			options: func(_ dbconn.Config, table, ack string) Options {
				opts := DefaultOptions()
				opts.AcceptBlocking = ack
				opts.AllowDestructive = table
				return opts
			},
			mismatch: mismatchIs(ErrAcceptBlockingMismatch),
		},
		// PostgreSQL has no concurrent drop for a partitioned index, so the
		// imperative front door refuses it with the partitioned-parent cause
		// until the lock is accepted; the loss is acknowledged on the events
		// table, so only the lock is left.
		"blocking DROP INDEX of a partitioned table's index": {
			sql: `DROP INDEX {schema}.events_kind_idx`,
			options: func(_ dbconn.Config, table, ack string) Options {
				opts := DefaultOptions()
				opts.AcceptBlocking = ack
				opts.AllowDestructive = strings.TrimSuffix(table, ".orders") + ".events"
				return opts
			},
			cause:             verdict.Cause(preflight.PartitionCauseConcurrentIndexDrop),
			mismatch:          mismatchIs(ErrAcceptBlockingMismatch),
			partitionedEvents: true,
		},
		"blocking REINDEX": {
			sql: `REINDEX INDEX {schema}.orders_qty_idx`,
			options: func(_ dbconn.Config, _, ack string) Options {
				opts := DefaultOptions()
				opts.AcceptBlocking = ack
				return opts
			},
			mismatch: mismatchIs(ErrAcceptBlockingMismatch),
		},
		// A column added with an inline UNIQUE builds its index under the
		// table's lock; the planner has no safer sequence for it.
		"submitted form that blocks the table": {
			sql: `ALTER TABLE {schema}.orders ADD COLUMN nickname text UNIQUE`,
			options: func(_ dbconn.Config, _, ack string) Options {
				opts := DefaultOptions()
				opts.Force = ack
				return opts
			},
			mismatch: mismatchIs(ErrForceMismatch),
		},
		// Writes are blocked, so the server needs no logical decoding and
		// only the restart is left to acknowledge. Without it a run resumes;
		// with a shadow no checkpoint records, it is refused and the shadow
		// stays, which is what the acknowledgement would discard.
		"copy-and-swap restart": {
			sql: `ALTER TABLE {schema}.orders ALTER COLUMN qty TYPE bigint`,
			options: func(cfg dbconn.Config, table, ack string) Options {
				opts := copySwap(cfg)
				opts.CopySwap.BlockWrites = table
				opts.CopySwap.Restart = ack
				return opts
			},
			mismatch: mismatchIs(ErrRestartMismatch),
			leftover: true,
		},
		// The test server runs with wal_level=replica, so without blocked
		// writes the route has no way to carry the table's changes, and the
		// refusal names the missing logical decoding.
		"copy-and-swap with the table's writes blocked": {
			sql: `ALTER TABLE {schema}.orders ALTER COLUMN qty TYPE bigint`,
			options: func(cfg dbconn.Config, _, ack string) Options {
				opts := copySwap(cfg)
				opts.CopySwap.BlockWrites = ack
				return opts
			},
			cause:    verdict.Cause(preflight.CopySwapCauseLogicalDecodingUnavailable),
			mismatch: mismatchIs(ErrBlockWritesMismatch),
		},
		// The orders table is given a DEFAULT partition in place of
		// orders_high, and orders_mid to attach beside it: the attach would
		// refuse the DEFAULT partition's writes inside the new bound until
		// it commits.
		"online attach beside a DEFAULT partition": {
			sql: `ALTER TABLE {schema}.orders ATTACH PARTITION {schema}.orders_mid FOR VALUES FROM (500) TO (600)`,
			options: func(cfg dbconn.Config, _, ack string) Options {
				opts := DefaultOptions()
				opts.Connection = cfg
				opts.AcceptDefaultWriteWindow = ack
				return opts
			},
			mismatch:          mismatchIs(ErrAcceptDefaultWriteWindowMismatch),
			cause:             verdict.CauseDefaultWriteWindow,
			partitionedOrders: true,
			setup: `
				ALTER TABLE {schema}.orders DETACH PARTITION {schema}.orders_high;
				CREATE TABLE {schema}.orders_default PARTITION OF {schema}.orders DEFAULT;
				CREATE TABLE {schema}.orders_mid (
					id   bigint,
					qty  integer,
					note text
				)`,
		},
	}
}

// withSetup runs the scenario's setup on the fixture and returns the
// table's catalog state after it, or before unchanged when there is none.
func (sc irreversibleScenario) withSetup(t *testing.T, pool *pgxpool.Pool, schema, before string) string {
	t.Helper()
	if sc.setup == "" {
		return before
	}
	_, err := pool.Exec(t.Context(), strings.ReplaceAll(sc.setup, "{schema}", schema))
	require.NoError(t, err)
	return tableCatalogState(t, pool, schema)
}

// Every operation in the acknowledgement registry is refused, with the
// registry's reason, when its acknowledgement is missing, and is a usage
// error from its own acknowledgement check when the acknowledgement names
// another table. Either way nothing executes: the table's columns,
// constraints, indexes, and index storage are unchanged, the engine wrote
// no checkpoint, and the table still takes writes. A new registry entry
// fails here until it has a scenario. The registry covers what a typed
// acknowledgement lifts on the imperative front door; irreversible engine
// steps no acknowledgement gates, such as reaping an orphaned slot, are
// outside it and tested where they live.
func TestIrreversibleOperationsAreGated(t *testing.T) {
	// A server of its own pinned to wal_level=replica: the block-writes
	// entry is refused only where the route cannot stream, and a shared
	// server (PG_DSN, a hosted fixture) may run with logical decoding on.
	serverURL := testutil.StartPostgresWithSettings(t, "wal_level=replica")

	scenarios := irreversibleScenarios()
	ops := irreversibleOps()
	keys := make(map[string]bool, len(ops))
	for _, op := range ops {
		keys[op.key] = true
	}
	for key := range scenarios {
		assert.True(t, keys[key], "scenario %q matches no registry entry", key)
	}

	for _, op := range ops {
		t.Run(op.key, func(t *testing.T) {
			sc, ok := scenarios[op.key]
			require.True(t, ok, "registry entry %q has no behaviour scenario", op.key)
			assertScenarioHasItsShape(t, op.key, sc.sql)

			if op.refusal != "" {
				t.Run("refused without the acknowledgement", func(t *testing.T) {
					cfg, pool, schema, before := newIrreversibleFixture(t, serverURL, sc.partitionedOrders)
					before = sc.withSetup(t, pool, schema, before)
					if sc.partitionedEvents {
						newPartitionedEvents(t, pool, schema)
					}
					table := schema + ".orders"
					v, err := Run(t.Context(), pool, parseIrreversible(t, sc.sql, schema), sc.options(cfg, table, ""))
					require.NoError(t, err, "a refusal is a verdict, not an error")
					assert.Equal(t, verdict.OutcomeRefused, v.Outcome)
					assert.Equal(t, op.refusal, v.Reason)
					assert.Equal(t, sc.cause, v.Cause, "the refusal comes from the entry's own gate")
					assertNothingExecuted(t, pool, schema, before)
					if sc.partitionedEvents {
						assertEventsIndexTreeStands(t, pool, schema)
					}
				})
			}

			if sc.leftover {
				t.Run("a stopped run's leftover stays without the acknowledgement", func(t *testing.T) {
					cfg, pool, schema, before := newIrreversibleFixture(t, serverURL, sc.partitionedOrders)
					before = sc.withSetup(t, pool, schema, before)
					table := schema + ".orders"
					shadow := pgx.Identifier{schema, schemachange.ShadowName(schema, "orders")}.Sanitize()
					_, err := pool.Exec(t.Context(), `CREATE TABLE `+shadow+` (id bigint PRIMARY KEY)`)
					require.NoError(t, err)

					v, err := Run(t.Context(), pool, parseIrreversible(t, sc.sql, schema), sc.options(cfg, table, ""))
					require.NoError(t, err, "a refusal is a verdict, not an error")
					assert.Equal(t, verdict.OutcomeRefused, v.Outcome)
					assert.Equal(t, verdict.Cause(schemachange.CauseShadowUnrecorded), v.Cause,
						"a shadow no checkpoint records is refused, not discarded")
					var stands bool
					require.NoError(t, pool.QueryRow(t.Context(), `SELECT to_regclass($1) IS NOT NULL`, shadow).Scan(&stands))
					assert.True(t, stands, "the leftover shadow is still there")
					assert.Equal(t, before, tableCatalogState(t, pool, schema), "the table's catalog is unchanged")
				})
			}

			t.Run("a usage error when the acknowledgement names another table", func(t *testing.T) {
				cfg, pool, schema, before := newIrreversibleFixture(t, serverURL, sc.partitionedOrders)
				before = sc.withSetup(t, pool, schema, before)
				if sc.partitionedEvents {
					newPartitionedEvents(t, pool, schema)
				}
				table := schema + ".orders"
				v, err := Run(t.Context(), pool, parseIrreversible(t, sc.sql, schema), sc.options(cfg, table, schema+".other"))
				require.Error(t, err)
				sc.mismatch(t, err)
				assert.Equal(t, verdict.Verdict{}, v, "an error before a verdict carries a zero verdict")
				assertNothingExecuted(t, pool, schema, before)
				if sc.partitionedEvents {
					assertEventsIndexTreeStands(t, pool, schema)
				}
			})
		})
	}
}

// assertScenarioHasItsShape requires a scenario filed under a destructive
// shape to run a statement of that shape, so a statement of another shape,
// refused under the same reason, cannot stand in as its evidence.
func assertScenarioHasItsShape(t *testing.T, key, sql string) {
	t.Helper()
	shape, ok := strings.CutPrefix(key, "shape: ")
	if !ok {
		return
	}
	ops, err := statement.ParseOps(strings.ReplaceAll(sql, "{schema}", "app"))
	require.NoError(t, err)
	shapes := make([]string, 0, len(ops))
	for _, op := range ops {
		shapes = append(shapes, statement.Op{Kind: op.Kind}.Describe())
	}
	require.Contains(t, shapes, shape, "scenario %q runs %q", key, sql)
}

// newIrreversibleFixture creates a database of its own on the server, so a
// subtest that leaks engine state cannot fail the ones after it, and in it
// the orders table — a column, a CHECK constraint, a NOT NULL, and an index
// for each entry to discard, and rows a copy would carry. It returns the
// connection config, a pool sized for copy-and-swap (a smaller one is
// refused before any gate runs, as a failure rather than a verdict), the
// schema, and the table's catalog state. Partitioned, the table is split by
// range of id into orders_low and orders_high, and the probe insert lands in
// orders_high.
func newIrreversibleFixture(t *testing.T, serverURL string, partitioned bool) (dbconn.Config, *pgxpool.Pool, string, string) {
	t.Helper()
	cfg := dbconn.Config{URL: testutil.NewDatabase(t, serverURL), MaxConnsFloor: CopySwapMinConns(copier.Options{})}
	pool, err := dbconn.NewPool(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(pool.Close)

	schema := testutil.NewSchema(t, pool)
	partitionBy := ""
	var partitions []string
	if partitioned {
		partitionBy = " PARTITION BY RANGE (id)"
		partitions = []string{
			`CREATE TABLE {schema}.orders_low PARTITION OF {schema}.orders FOR VALUES FROM (MINVALUE) TO (500)`,
			`CREATE TABLE {schema}.orders_high PARTITION OF {schema}.orders FOR VALUES FROM (500) TO (MAXVALUE)`,
		}
	}
	for _, sql := range append(append([]string{`
		CREATE TABLE {schema}.orders (
			id   bigint PRIMARY KEY,
			qty  integer NOT NULL CONSTRAINT orders_qty_positive CHECK (qty > 0),
			note text NOT NULL
		)` + partitionBy}, partitions...),
		`CREATE INDEX orders_qty_idx ON {schema}.orders (qty)`, `
		INSERT INTO {schema}.orders (id, qty, note)
		SELECT g, g, 'note ' || g
		FROM generate_series(1, 100) g`,
	) {
		_, err := pool.Exec(t.Context(), strings.ReplaceAll(sql, "{schema}", schema))
		require.NoError(t, err)
	}
	return cfg, pool, schema, tableCatalogState(t, pool, schema)
}

func parseIrreversible(t *testing.T, sql, schema string) statement.Statement {
	t.Helper()
	st, err := statement.ParseOne(strings.ReplaceAll(sql, "{schema}", schema))
	require.NoError(t, err)
	return st
}

// tableCatalogState renders the orders table's columns with their types
// and nullability, its constraints, and its indexes with their storage
// files, so a dropped, added, retyped, rebuilt, or swapped-in object
// changes it.
func tableCatalogState(t *testing.T, pool *pgxpool.Pool, schema string) string {
	t.Helper()
	var state string
	require.NoError(t, pool.QueryRow(t.Context(), `
		WITH tbl AS (SELECT ($1 || '.orders')::regclass AS oid)
		SELECT concat_ws(E'\n',
			(SELECT string_agg(format('column %s %s notnull=%s', attname, format_type(atttypid, atttypmod), attnotnull), E'\n' ORDER BY attnum)
			 FROM pg_attribute, tbl
			 WHERE attrelid = tbl.oid AND attnum > 0 AND NOT attisdropped),
			(SELECT string_agg(format('constraint %s %s', conname, pg_get_constraintdef(c.oid)), E'\n' ORDER BY conname)
			 FROM pg_constraint c, tbl
			 WHERE conrelid = tbl.oid),
			(SELECT string_agg(format('index %s file=%s', i.relname, i.relfilenode), E'\n' ORDER BY i.relname)
			 FROM pg_index x JOIN pg_class i ON i.oid = x.indexrelid, tbl
			 WHERE x.indrelid = tbl.oid),
			format('table oid=%s', (SELECT oid FROM tbl)))`, schema).Scan(&state))
	return state
}

// assertNothingExecuted pins the oracle every refusal and usage error
// shares: the catalog state is what it was, no checkpoint row exists for
// the table, and an insert still succeeds, so no write fence stands.
func assertNothingExecuted(t *testing.T, pool *pgxpool.Pool, schema, before string) {
	t.Helper()
	assert.Equal(t, before, tableCatalogState(t, pool, schema), "the table's catalog is unchanged")

	var engineSchema bool
	require.NoError(t, pool.QueryRow(t.Context(),
		`SELECT EXISTS (SELECT 1 FROM pg_namespace WHERE nspname = $1)`, preflight.EngineSchema).Scan(&engineSchema))
	assert.False(t, engineSchema, "no copy-and-swap checkpoint was written")

	tx, err := pool.Begin(t.Context())
	require.NoError(t, err)
	defer func() {
		if err := tx.Rollback(context.WithoutCancel(t.Context())); err != nil {
			t.Logf("roll back the probe insert: %v", err)
		}
	}()
	_, err = tx.Exec(t.Context(), fmt.Sprintf(
		`INSERT INTO %s.orders (id, qty, note) VALUES (1000, 1, 'probe')`, schema))
	assert.NoError(t, err, "the table still takes writes")
}
