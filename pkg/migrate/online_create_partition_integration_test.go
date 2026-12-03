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
			assert.Equal(t, "FOR VALUES FROM ('2028-01-01') TO ('2029-01-01')", partitionBoundOf(t, pool, schema, "orders_2028"))
			// The parent's key and CHECK; no proof CHECK is left.
			assert.Equal(t, 2, constraintsOn(t, pool, schema, "orders_2028"))

			again, err := migrate.Run(t.Context(), pool, parseOne(t, sql), opts)
			require.NoError(t, err)
			assert.Equal(t, verdict.OutcomeExecuted, again.Outcome)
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
	})
}
