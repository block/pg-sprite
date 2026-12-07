package migrate_test

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/migrate"
	"github.com/block/pg-sprite/pkg/verdict"
)

// A DROP INDEX of an index that is gone — here dropped after the first
// refusal, as a drop whose commit the client could not confirm leaves it —
// is refused with cause index-not-found and no safer idiom, so automation
// that resubmits the idiom is not sent to drop concurrently an index that
// does not exist. The same plain drop of the index while it exists keeps
// DROP INDEX CONCURRENTLY. Each form keeps the class and owner the gate gives
// it, so the cause is what tells a consumer the index is gone.
func TestRunRefusesADropOfAnIndexThatIsGoneWithoutTheConcurrentIdiom(t *testing.T) {
	pool := partitionedDropPool(t)
	schema := testutil.NewSchema(t, pool)
	_, err := pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %[1]s.orders (
			id bigint PRIMARY KEY,
			total numeric
		);
		CREATE INDEX orders_total_idx ON %[1]s.orders (total)`, schema))
	require.NoError(t, err)
	drop := fmt.Sprintf("DROP INDEX %s.orders_total_idx", schema)

	v, err := migrate.Run(t.Context(), pool, parseOne(t, drop), runOptions())
	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeRefused, v.Outcome)
	assert.Equal(t, verdict.ReasonIndexStatement, v.Reason)
	assert.Empty(t, v.Cause)
	assert.Equal(t, "DROP INDEX CONCURRENTLY", v.SaferIdiom, "the index exists, so the concurrent drop is the safe idiom")

	_, err = pool.Exec(t.Context(), fmt.Sprintf(`DROP INDEX %s.orders_total_idx`, schema))
	require.NoError(t, err)

	tests := []struct {
		sql   string
		class verdict.Class
		owner verdict.Owner
	}{
		{sql: drop, class: verdict.ClassByDesign},
		{
			sql:   fmt.Sprintf("DROP INDEX CONCURRENTLY %s.orders_total_idx", schema),
			class: verdict.ClassNoOnlineSafetyProblem,
			owner: verdict.OwnerDirectOperator,
		},
		// Unqualified, the name resolves on the connection's search_path,
		// which does not hold the test schema.
		{sql: "DROP INDEX orders_total_idx", class: verdict.ClassByDesign},
	}
	for _, tt := range tests {
		t.Run(tt.sql, func(t *testing.T) {
			v, err := migrate.Run(t.Context(), pool, parseOne(t, tt.sql), runOptions())
			require.NoError(t, err)
			assert.Equal(t, verdict.OutcomeRefused, v.Outcome)
			assert.Equal(t, verdict.ReasonIndexStatement, v.Reason)
			assert.Equal(t, verdict.CauseIndexNotFound, v.Cause)
			assert.Equal(t, tt.class, v.Class)
			assert.Equal(t, tt.owner, v.Owner)
			assert.Empty(t, v.SaferIdiom, "there is no index to drop concurrently")
		})
	}
}

// A DROP INDEX that names a table is refused with its own cause,
// relation-not-an-index, not index-not-found: the table is still there, so
// the operator is pointed at the name, not at an earlier drop that never
// happened.
func TestRunRefusesADropIndexOfATableAsNotAnIndex(t *testing.T) {
	pool := partitionedDropPool(t)
	schema := testutil.NewSchema(t, pool)
	_, err := pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %s.orders (
			id bigint PRIMARY KEY
		)`, schema))
	require.NoError(t, err)

	v, err := migrate.Run(t.Context(), pool, parseOne(t, fmt.Sprintf("DROP INDEX %s.orders", schema)), runOptions())
	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeRefused, v.Outcome)
	assert.Equal(t, verdict.ReasonIndexStatement, v.Reason)
	assert.Equal(t, verdict.CauseRelationNotAnIndex, v.Cause)
	assert.Equal(t, verdict.ClassByDesign, v.Class)
	assert.Empty(t, v.SaferIdiom, "no form of DROP INDEX drops a table")
}

// An index that exists keeps the concurrent idiom whatever its state or
// spelling: an invalid index a failed concurrent build left behind is still
// an index to drop, and a mixed-case name resolves as quoted.
func TestRunKeepsTheConcurrentIdiomForAnIndexThatExists(t *testing.T) {
	pool := partitionedDropPool(t)
	schema := testutil.NewSchema(t, pool)
	_, err := pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE TABLE %[1]s.orders (
			id bigint PRIMARY KEY,
			total numeric
		);
		INSERT INTO %[1]s.orders (id, total) VALUES (1, 10), (2, 10);
		CREATE INDEX "Orders_Id_Idx" ON %[1]s.orders (id)`, schema))
	require.NoError(t, err)
	// The duplicate totals fail the unique build after its catalog entry
	// committed, which leaves the index invalid.
	_, err = pool.Exec(t.Context(), fmt.Sprintf(`
		CREATE UNIQUE INDEX CONCURRENTLY orders_total_key ON %s.orders (total)`, schema))
	require.Error(t, err)
	var valid bool
	require.NoError(t, pool.QueryRow(t.Context(), `
		SELECT i.indisvalid
		FROM pg_catalog.pg_index i
		WHERE i.indexrelid = pg_catalog.to_regclass($1)`, schema+".orders_total_key").Scan(&valid))
	require.False(t, valid, "the failed build leaves an invalid index")

	for _, sql := range []string{
		fmt.Sprintf("DROP INDEX %s.orders_total_key", schema),
		fmt.Sprintf(`DROP INDEX %s."Orders_Id_Idx"`, schema),
	} {
		t.Run(sql, func(t *testing.T) {
			v, err := migrate.Run(t.Context(), pool, parseOne(t, sql), runOptions())
			require.NoError(t, err)
			assert.Equal(t, verdict.OutcomeRefused, v.Outcome)
			assert.Equal(t, verdict.ReasonIndexStatement, v.Reason)
			assert.Empty(t, v.Cause)
			assert.Equal(t, "DROP INDEX CONCURRENTLY", v.SaferIdiom)
		})
	}
}
