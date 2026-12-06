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
// DROP INDEX CONCURRENTLY.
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

	for _, sql := range []string{
		drop,
		fmt.Sprintf("DROP INDEX CONCURRENTLY %s.orders_total_idx", schema),
		// The name of a table is not an index either.
		fmt.Sprintf("DROP INDEX %s.orders", schema),
	} {
		t.Run(sql, func(t *testing.T) {
			v, err := migrate.Run(t.Context(), pool, parseOne(t, sql), runOptions())
			require.NoError(t, err)
			assert.Equal(t, verdict.OutcomeRefused, v.Outcome)
			assert.Equal(t, verdict.ReasonIndexStatement, v.Reason)
			assert.Equal(t, verdict.CauseIndexNotFound, v.Cause)
			assert.Empty(t, v.SaferIdiom, "there is no index to drop concurrently")
		})
	}
}
