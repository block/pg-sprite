package executor

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// lockedRoundTrips is a pgx tracer that counts what its pool's connections
// send from the first LOCK TABLE through the COMMIT: one for each statement
// sent alone and one for each batch, which pgx sends together.
type lockedRoundTrips struct {
	locked atomic.Bool
	n      atomic.Int64
}

func (c *lockedRoundTrips) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if strings.HasPrefix(data.SQL, "LOCK TABLE ") {
		c.locked.Store(true)
	}
	if c.locked.Load() {
		c.n.Add(1)
	}
	if strings.EqualFold(data.SQL, "commit") {
		c.locked.Store(false)
	}
	return ctx
}

func (c *lockedRoundTrips) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func (c *lockedRoundTrips) TraceBatchStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceBatchStartData) context.Context {
	if c.locked.Load() {
		c.n.Add(1)
	}
	return ctx
}

func (c *lockedRoundTrips) TraceBatchQuery(context.Context, *pgx.Conn, pgx.TraceBatchQueryData) {}

func (c *lockedRoundTrips) TraceBatchEnd(context.Context, *pgx.Conn, pgx.TraceBatchEndData) {}

// dailyCodes creates events with one leaf per day and the partitioned
// index events_code_day_idx over the varchar(10) column a retype widens,
// and gives the partitioned index and every leaf's index a comment. It
// returns the leaf indexes' names.
func (f attachProofFixture) dailyCodes(t *testing.T, leaves int) []string {
	t.Helper()
	f.exec(t, `
		CREATE TABLE %[1]s.events (
		    id   bigint      NOT NULL,
		    code varchar(10) NOT NULL,
		    day  date        NOT NULL
		) PARTITION BY RANGE (day)`)
	for day := range leaves {
		f.exec(t, fmt.Sprintf(`
			CREATE TABLE %%[1]s.events_d%03d PARTITION OF %%[1]s.events
			    FOR VALUES FROM ('2026-01-01'::date + %d) TO ('2026-01-01'::date + %d)`, day, day, day+1))
	}
	f.exec(t, `CREATE INDEX events_code_day_idx ON %[1]s.events (code, day)`)
	f.exec(t, `COMMENT ON INDEX %[1]s.events_code_day_idx IS 'codes by day, the root''s \ comment'`)
	names := make([]string, 0, leaves)
	for day := range leaves {
		name := fmt.Sprintf("events_d%03d_code_day_idx", day)
		f.exec(t, fmt.Sprintf(`COMMENT ON INDEX %%[1]s.%s IS 'day %d''s codes'`, name, day))
		names = append(names, name)
	}
	return names
}

// lockedSwapRoundTrips builds the copies of events_code_day_idx, runs the
// swap that widens code to varchar(20) on a pool that counts round trips,
// and returns how many the swap made while it held the tree's lock.
func (f attachProofFixture) lockedSwapRoundTrips(t *testing.T) int64 {
	t.Helper()
	copies, err := buildRetypeIndexCopies(t.Context(), f.pool, f.schema, "events_code_day_idx", attachIndexBudget, nil)
	require.NoError(t, err)
	root := f.retypeIndexes(t, "events")["events_code_day_idx"]
	counter := &lockedRoundTrips{}
	cfg := f.pool.Config().Copy()
	cfg.MaxConns = 1
	cfg.ConnConfig.Tracer = counter
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(pool.Close)

	require.NoError(t, f.swapAttempt(t, pool, root.oid, copies))

	require.False(t, counter.locked.Load(), "the swap committed")
	return counter.n.Load()
}

// The swap's round trips under the tree's ACCESS EXCLUSIVE lock do not
// grow with the leaves: it reads every copy in one statement and sends each
// tree's creates, renames, attaches, and comments as one batch, so a tree
// of thirty leaves holds the lock for as many round trips as one of three.
// Every leaf still ends with its own name and comment, and the root's
// comment, with a quote and a backslash, comes back as it was.
func TestRetypeSwapRoundTripsUnderTheLockDoNotGrowWithLeaves(t *testing.T) {
	withAttachProofServer(t, func(t *testing.T, newFixture func(t *testing.T) attachProofFixture) {
		counts := map[int]int64{}
		for _, leaves := range []int{3, 30} {
			f := newFixture(t)
			names := f.dailyCodes(t, leaves)

			counts[leaves] = f.lockedSwapRoundTrips(t)

			assert.Equal(t, "character varying(20)", f.columnTypeOf(t, "events", "code"))
			root := f.retypeIndexes(t, "events")["events_code_day_idx"]
			assert.True(t, root.valid)
			assert.Equal(t, `codes by day, the root's \ comment`, f.indexComment(t, "events_code_day_idx"))
			for day, name := range names {
				got, ok := f.retypeIndexes(t, fmt.Sprintf("events_d%03d", day))[name]
				require.True(t, ok, "the copy took the name %s", name)
				assert.Equal(t, "events_code_day_idx", got.attachedTo)
				assert.Equal(t, fmt.Sprintf("day %d's codes", day), f.indexComment(t, name))
			}
		}
		assert.Equal(t, counts[3], counts[30], "round trips under the lock with 3 leaves and with 30")
	})
}
