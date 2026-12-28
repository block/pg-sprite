package migrate_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/migrate"
	"github.com/block/pg-sprite/pkg/statement"
	"github.com/block/pg-sprite/pkg/verdict"
)

// These tests run a CREATE TABLE ... PARTITION OF through migrate.Run: it
// runs as the online create of a partition, which creates the table
// standalone and attaches it online, instead of the plain statement's
// ACCESS EXCLUSIVE on the parent.

// createOrders2028 creates a 2028 partition of the orders table
// ordersToAttach makes.
const createOrders2028 = `
	CREATE TABLE %[1]s.orders_2028
	    PARTITION OF %[1]s.orders
	    FOR VALUES FROM ('2028-01-01') TO ('2029-01-01')`

func TestRunCreatesAPartitionOnline(t *testing.T) {
	withAttachServer(t, func(t *testing.T, newSchema func(t *testing.T) (*pgxpool.Pool, migrate.Options, string)) {
		// While a reader holds ACCESS SHARE on orders, the plain statement
		// waits for ACCESS EXCLUSIVE and fails on its lock budget. Run
		// creates orders_2028 and attaches it with the parent's key and
		// CHECK without waiting on the reader, and reports the change on the
		// partitioned parent. The same statement again finds the partition
		// and changes nothing.
		t.Run("runs as the online create beside a reader of the parent", func(t *testing.T) {
			pool, opts, schema := newSchema(t)
			reader, err := pool.Begin(t.Context())
			require.NoError(t, err)
			t.Cleanup(func() { assert.NoError(t, reader.Rollback(context.WithoutCancel(t.Context()))) })
			_, err = reader.Exec(t.Context(), fmt.Sprintf(`SELECT count(*) FROM %s.orders`, schema))
			require.NoError(t, err)

			plain, err := pool.Begin(t.Context())
			require.NoError(t, err)
			_, err = plain.Exec(t.Context(), `SET LOCAL lock_timeout = '200ms'`)
			require.NoError(t, err)
			_, err = plain.Exec(t.Context(), fmt.Sprintf(`
				CREATE TABLE %[1]s.orders_plain
				    PARTITION OF %[1]s.orders
				    FOR VALUES FROM ('2030-01-01') TO ('2031-01-01')`, schema))
			var pgErr *pgconn.PgError
			require.True(t, errors.As(err, &pgErr), "the plain statement waits on the reader: %v", err)
			assert.Equal(t, "55P03", pgErr.Code)
			require.NoError(t, plain.Rollback(t.Context()))

			sql := fmt.Sprintf(createOrders2028, schema)
			v, err := migrate.Run(t.Context(), pool, parseOne(t, sql), opts)
			require.NoError(t, err)
			assert.Equal(t, verdict.OutcomeExecuted, v.Outcome)
			assert.Equal(t, schema+".orders", v.Table)
			assert.Equal(t, sql, v.Statement)
			assert.Equal(t, &verdict.AttachScans{Table: "skipped", DefaultPartition: "no-default-partition"}, v.AttachScans)
			assert.Equal(t, "FOR VALUES FROM ('2028-01-01') TO ('2029-01-01')", partitionBoundOf(t, pool, schema, "orders_2028"))
			// The parent's key and CHECK; no proof CHECK is left.
			assert.Equal(t, 2, constraintsOn(t, pool, schema, "orders_2028"))

			again, err := migrate.Run(t.Context(), pool, parseOne(t, sql), opts)
			require.NoError(t, err)
			assert.Equal(t, verdict.OutcomeExecuted, again.Outcome)
			assert.Nil(t, again.AttachScans, "the rerun finds the partition and runs no ATTACH")
			assert.Equal(t, 2, constraintsOn(t, pool, schema, "orders_2028"))
		})

		// The online attach takes only a schema-qualified parent, so an
		// unqualified one is refused before anything is created.
		t.Run("refuses an unqualified parent", func(t *testing.T) {
			pool, opts, schema := newSchema(t)

			v, err := migrate.Run(t.Context(), pool, parseOne(t, fmt.Sprintf(`
				CREATE TABLE %[1]s.orders_2028
				    PARTITION OF orders
				    FOR VALUES FROM ('2028-01-01') TO ('2029-01-01')`, schema)), opts)
			require.NoError(t, err)
			assert.Equal(t, verdict.OutcomeRefused, v.Outcome)
			assert.Equal(t, verdict.ReasonUnsupportedStatement, v.Reason)
			assert.False(t, tableExists(t, pool, schema, "orders_2028"))
		})

		// The statement has no blocking form the engine would substitute,
		// so --force names nothing to override and is a usage error.
		t.Run("refuses an acknowledgement", func(t *testing.T) {
			pool, opts, schema := newSchema(t)
			opts.Force = schema + ".orders_2028"

			_, err := migrate.Run(t.Context(), pool, parseOne(t, fmt.Sprintf(createOrders2028, schema)), opts)
			require.ErrorIs(t, err, migrate.ErrCreatePartitionAcknowledgement)
			assert.False(t, tableExists(t, pool, schema, "orders_2028"))
		})

		// Creating a partition beside a DEFAULT partition opens the online
		// attach's write window on it: the DEFAULT partition's proof refuses
		// writes inside the new bound until the attach commits. The engine
		// never accepts that on the operator's behalf, so the create is
		// refused as the attach is, by design with its own cause, before the
		// table is created, and the detail names the acknowledgement for the
		// parent.
		t.Run("refuses a parent with a DEFAULT partition", func(t *testing.T) {
			pool, opts, schema := newSchema(t)
			_, err := pool.Exec(t.Context(), fmt.Sprintf(`
				CREATE TABLE %[1]s.orders_default PARTITION OF %[1]s.orders DEFAULT`, schema))
			require.NoError(t, err)
			sql := fmt.Sprintf(createOrders2028, schema)

			v, err := migrate.Run(t.Context(), pool, parseOne(t, sql), opts)
			require.NoError(t, err)
			assert.Equal(t, verdict.OutcomeRefused, v.Outcome)
			assert.Equal(t, verdict.ReasonUnsupportedStatement, v.Reason)
			assert.Equal(t, verdict.ClassByDesign, v.Class)
			assert.Equal(t, verdict.CauseDefaultWriteWindow, v.Cause)
			assert.Equal(t, schema+".orders", v.Table)
			assert.Equal(t, sql, v.Statement)
			assert.Contains(t, v.Detail, "--accept-default-write-window "+schema+".orders")
			assert.False(t, tableExists(t, pool, schema, "orders_2028"), "nothing was created")
			assert.Equal(t, 2, constraintsOn(t, pool, schema, "orders_default"), "the parent's key and CHECK, and no proof")
		})

		// A parent key the attach cannot give the table is known before the
		// table exists, since the create makes it LIKE the parent: the dry
		// run's admission and the run refuse it as a capability boundary,
		// and nothing is created. The DEFERRABLE key checks uniqueness only
		// at commit, and the key the attach builds is checked at once.
		t.Run("refuses a parent key the attach cannot give the table", func(t *testing.T) {
			pool, opts, schema := newSchema(t)
			_, err := pool.Exec(t.Context(), fmt.Sprintf(`
				ALTER TABLE %[1]s.orders
				    ADD CONSTRAINT orders_id_day_total_key UNIQUE (id, day, total) DEFERRABLE`, schema))
			require.NoError(t, err)
			sql := fmt.Sprintf(createOrders2028, schema)
			created, ok, err := statement.CreatedPartition(sql)
			require.NoError(t, err)
			require.True(t, ok)

			dry, refused, _, err := migrate.AdmitCreatePartitionCatalog(t.Context(), pool, parseOne(t, sql), parseOne(t, created.AttachSQL), opts)
			require.NoError(t, err)
			require.True(t, refused)
			assert.Equal(t, verdict.OutcomeRefused, dry.Outcome)
			assert.Equal(t, verdict.ClassCapabilityBoundary, dry.Class)

			v, err := migrate.Run(t.Context(), pool, parseOne(t, sql), opts)
			require.NoError(t, err)
			assert.Equal(t, verdict.OutcomeRefused, v.Outcome, v.Detail)
			assert.Equal(t, verdict.ReasonUnsupportedStatement, v.Reason)
			assert.Equal(t, verdict.ClassCapabilityBoundary, v.Class)
			assert.Equal(t, dry.Detail, v.Detail, "the dry run and the run refuse alike")
			assert.False(t, tableExists(t, pool, schema, "orders_2028"), "nothing was created")
		})

		// With the window accepted for the parent, the create runs beside
		// the DEFAULT partition: the DEFAULT partition's row outside the
		// bound stays there, orders_2028 is created and attached, and no
		// proof CHECK is left on either table.
		t.Run("runs beside a DEFAULT partition once the window is accepted", func(t *testing.T) {
			pool, opts, schema := newSchema(t)
			_, err := pool.Exec(t.Context(), fmt.Sprintf(`
				CREATE TABLE %[1]s.orders_default PARTITION OF %[1]s.orders DEFAULT;
				INSERT INTO %[1]s.orders (id, day, total) VALUES (1, '2030-06-01', 5)`, schema))
			require.NoError(t, err)
			opts.AcceptDefaultWriteWindow = schema + ".orders"

			v, err := migrate.Run(t.Context(), pool, parseOne(t, fmt.Sprintf(createOrders2028, schema)), opts)
			require.NoError(t, err)
			assert.Equal(t, verdict.OutcomeExecuted, v.Outcome, v.Detail)
			assert.Equal(t, &verdict.AttachScans{Table: "skipped", DefaultPartition: "skipped"}, v.AttachScans)
			assert.Equal(t, "FOR VALUES FROM ('2028-01-01') TO ('2029-01-01')", partitionBoundOf(t, pool, schema, "orders_2028"))
			assert.Equal(t, 2, constraintsOn(t, pool, schema, "orders_2028"), "the parent's key and CHECK, and no proof")
			assert.Equal(t, 2, constraintsOn(t, pool, schema, "orders_default"), "the parent's key and CHECK, and no proof")
		})

		// The window is the parent's, so the acknowledgement names the
		// parent; one naming the new partition is a usage error, and
		// nothing is created.
		t.Run("refuses a window acknowledgement that names the new partition", func(t *testing.T) {
			pool, opts, schema := newSchema(t)
			opts.AcceptDefaultWriteWindow = schema + ".orders_2028"

			_, err := migrate.Run(t.Context(), pool, parseOne(t, fmt.Sprintf(createOrders2028, schema)), opts)
			require.ErrorIs(t, err, migrate.ErrAcceptDefaultWriteWindowMismatch)
			mismatch, ok := errors.AsType[*migrate.AcknowledgementMismatchError](err)
			require.True(t, ok)
			assert.Equal(t, schema+".orders", mismatch.Table)
			assert.False(t, tableExists(t, pool, schema, "orders_2028"))
		})
	})
}
