package migrate_test

import (
	"fmt"
	"math"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
	"github.com/block/pg-sprite/pkg/migrate"
	"github.com/block/pg-sprite/pkg/verdict"
)

// sequenceRow is what pg_sequence stores for one sequence.
type sequenceRow struct {
	dataType                          string
	start, min, max, increment, cache int64
	cycle                             bool
}

// liveSequence reads a sequence's stored parameters from pg_sequence.
func liveSequence(t *testing.T, pool *pgxpool.Pool, schema, name string) sequenceRow {
	t.Helper()
	var row sequenceRow
	err := pool.QueryRow(t.Context(), `
		SELECT pg_catalog.format_type(s.seqtypid, NULL), s.seqstart, s.seqmin, s.seqmax, s.seqincrement, s.seqcache, s.seqcycle
		FROM pg_catalog.pg_sequence s
		JOIN pg_catalog.pg_class c ON c.oid = s.seqrelid
		JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = $1 AND c.relname = $2`, schema, name).
		Scan(&row.dataType, &row.start, &row.min, &row.max, &row.increment, &row.cache, &row.cycle)
	require.NoError(t, err, "read sequence %s.%s", schema, name)
	return row
}

// The imperative door creates a sequence in the named schema with the
// declared parameters, refuses a second CREATE SEQUENCE at a name a relation
// holds as a collision without changing the occupant, and refuses a table
// acknowledgement, which does not apply to a sequence.
func TestRunCreatesASequence(t *testing.T) {
	pool := enumPool(t)
	schema := testutil.NewSchema(t, pool)

	v, err := migrate.Run(t.Context(), pool, parseOne(t, fmt.Sprintf("CREATE SEQUENCE %s.ticket AS integer START 100 INCREMENT 10", schema)), runOptions())
	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeExecuted, v.Outcome, "%s: %s", v.Reason, v.Detail)
	assert.Equal(t, sequenceRow{dataType: "integer", start: 100, min: 1, max: math.MaxInt32, increment: 10, cache: 1}, liveSequence(t, pool, schema, "ticket"))

	v, err = migrate.Run(t.Context(), pool, parseOne(t, fmt.Sprintf("CREATE SEQUENCE %s.ticket", schema)), runOptions())
	require.NoError(t, err)
	assert.Equal(t, verdict.OutcomeRefused, v.Outcome)
	assert.Equal(t, verdict.ReasonCreateCollision, v.Reason)
	assert.Contains(t, v.Detail, "nothing was executed")
	assert.Equal(t, int64(100), liveSequence(t, pool, schema, "ticket").start, "the occupant is unchanged")

	opts := runOptions()
	opts.AllowDestructive = schema + ".orders"
	_, err = migrate.Run(t.Context(), pool, parseOne(t, fmt.Sprintf("CREATE SEQUENCE %s.other", schema)), opts)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "creating a sequence")
}
