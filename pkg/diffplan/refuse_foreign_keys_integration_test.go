package diffplan_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/diffplan"
	"github.com/block/pg-sprite/pkg/executor"
	"github.com/block/pg-sprite/pkg/plan"
	"github.com/block/pg-sprite/pkg/router"
	"github.com/block/pg-sprite/pkg/schemadiff"
	"github.com/block/pg-sprite/pkg/verdict"
)

// A project that keeps foreign keys out of its schema plans with
// RefuseForeignKeys. A plan that would add a key is refused before anything
// runs, whether the key comes with a new table or is added to an existing
// one, changed under its name, or moved to a new name. A key the live table
// already has is left alone: keeping it as it is plans nothing, and removing
// it from the file plans its drop as usual. A statement pg-sprite refuses on
// its own keeps that refusal.
func TestRefuseForeignKeysRefusesEveryKeyAPlanAdds(t *testing.T) {
	ctx := t.Context()
	pool, schema := foreignKeyPool(t)
	planWith := func(t *testing.T, desired string) plan.Report {
		t.Helper()
		report, err := diffplan.Plan(ctx, pool, diffplan.Request{
			Schema: schema, Desired: parseDesired(t, desired), RefuseForeignKeys: true,
		})
		require.NoError(t, err)
		return report
	}
	requireRefusedKey := func(t *testing.T, report plan.Report, kind schemadiff.ChangeKind) {
		t.Helper()
		assert.Equal(t, router.DispositionRefuse, report.Disposition)
		assert.Equal(t, verdict.ReasonForeignKeyRefused, report.Reason)
		var refused []plan.Statement
		for _, st := range report.Statements {
			if st.Disposition == router.DispositionRefuse {
				refused = append(refused, st)
			}
		}
		require.Len(t, refused, 1)
		assert.Equal(t, kind, refused[0].Kind)
		assert.Equal(t, verdict.ReasonForeignKeyRefused, refused[0].Reason)
		assert.Equal(t, verdict.ClassProjectRule, refused[0].Class)
		assert.Empty(t, refused[0].ExecSQL)
	}

	t.Run("new table that declares a key", func(t *testing.T) {
		report := planWith(t, ordersWithForeignKey)
		require.Len(t, report.Statements, 1)
		requireRefusedKey(t, report, schemadiff.ChangeCreateTable)

		// The same file plans and runs when the run does not refuse keys.
		allowed := planOrders(t, ctx, pool, schema, ordersWithForeignKey)
		assert.Equal(t, router.DispositionExecute, allowed.Disposition)
	})

	t.Run("new table without a key", func(t *testing.T) {
		report := planWith(t, ordersWithoutForeignKey)
		assert.Equal(t, router.DispositionExecute, report.Disposition)
		assert.Empty(t, report.Reason)
	})

	t.Run("key added to an existing table", func(t *testing.T) {
		_, err := pool.Exec(ctx, fmt.Sprintf(`CREATE TABLE %s.orders (id bigint PRIMARY KEY, user_id bigint NOT NULL)`, schema))
		require.NoError(t, err)
		t.Cleanup(func() { dropOrders(t, pool, schema) })

		report := planWith(t, ordersWithForeignKey)
		requireRefusedKey(t, report, schemadiff.ChangeAddForeignKey)
	})

	t.Run("key the live table already has", func(t *testing.T) {
		_, err := pool.Exec(ctx, fmt.Sprintf(`CREATE TABLE %s.orders (id bigint PRIMARY KEY, user_id bigint NOT NULL REFERENCES %s.users (id))`, schema, schema))
		require.NoError(t, err)
		t.Cleanup(func() { dropOrders(t, pool, schema) })

		kept := planWith(t, ordersWithForeignKey)
		assert.Equal(t, router.DispositionExecute, kept.Disposition)
		assert.Empty(t, kept.Reason)
		assert.Empty(t, kept.Statements)

		dropped := planWith(t, ordersWithoutForeignKey)
		assert.Equal(t, router.DispositionExecute, dropped.Disposition)
		require.Len(t, dropped.Statements, 1)
		requireForeignKeyDrop(t, schema, dropped.Statements[0])
	})

	// A key changed under its name, or moved to a new one, is planned as an
	// added key, so the run refuses it like any other.
	t.Run("key changed under the same name", func(t *testing.T) {
		_, err := pool.Exec(ctx, fmt.Sprintf(`CREATE TABLE %s.orders (id bigint PRIMARY KEY, user_id bigint NOT NULL REFERENCES %s.users (id))`, schema, schema))
		require.NoError(t, err)
		t.Cleanup(func() { dropOrders(t, pool, schema) })

		report := planWith(t, `
CREATE TABLE orders (
    id bigint PRIMARY KEY,
    user_id bigint NOT NULL,
    CONSTRAINT orders_user_id_fkey FOREIGN KEY (user_id) REFERENCES users (id) ON DELETE CASCADE
);`)
		requireRefusedKey(t, report, schemadiff.ChangeAddForeignKey)
	})

	t.Run("key moved to a new name", func(t *testing.T) {
		_, err := pool.Exec(ctx, fmt.Sprintf(`CREATE TABLE %s.orders (id bigint PRIMARY KEY, user_id bigint NOT NULL REFERENCES %s.users (id))`, schema, schema))
		require.NoError(t, err)
		t.Cleanup(func() { dropOrders(t, pool, schema) })

		report := planWith(t, `
CREATE TABLE orders (
    id bigint PRIMARY KEY,
    user_id bigint NOT NULL,
    CONSTRAINT orders_user_fk FOREIGN KEY (user_id) REFERENCES users (id)
);`)
		requireRefusedKey(t, report, schemadiff.ChangeAddForeignKey)
	})

	// A new table the create path refuses for its shape reports that
	// refusal, not the project's rule: removing the key would not let it
	// run.
	t.Run("new table refused for its shape that also declares a key", func(t *testing.T) {
		report := planWith(t, `
CREATE TABLE IF NOT EXISTS orders (
    id bigint PRIMARY KEY,
    user_id bigint NOT NULL REFERENCES users (id)
);`)
		require.Len(t, report.Statements, 1)
		assert.Equal(t, router.DispositionRefuse, report.Disposition)
		assert.Equal(t, verdict.ReasonUnsupportedStatement, report.Reason)
		st := report.Statements[0]
		assert.Equal(t, router.DispositionRefuse, st.Disposition)
		assert.Equal(t, verdict.ReasonUnsupportedStatement, st.Reason)
		assert.Equal(t, executor.CreateShapeIfNotExists, st.Cause)
	})
}

// dropOrders drops the orders table a subtest created, so the next subtest
// starts from the users table alone. It runs as a cleanup, after the test
// context is cancelled, so it detaches from that cancellation.
func dropOrders(t *testing.T, pool *pgxpool.Pool, schema string) {
	t.Helper()
	_, err := pool.Exec(context.WithoutCancel(t.Context()), fmt.Sprintf(`DROP TABLE %s.orders`, schema))
	assert.NoError(t, err)
}
