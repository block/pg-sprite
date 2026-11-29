package loadproof_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
)

// errNoOutageWriteAtOrBelowFrontier reports a copy kill whose outage held
// no write at or below the killed copy's saved watermark, so the resumed
// copy itself carried every write the outage held and the kept slot was
// not shown to carry any.
var errNoOutageWriteAtOrBelowFrontier = errors.New("no write while the binary was down landed at or below the killed copy's saved watermark")

// checkOutageWritesAtOrBelow counts the keys written while no binary ran
// that are at or below frontier, the key the killed copy's save had landed
// through, and requires at least one. A row at or below the frontier is
// already in the shadow, and the resumed copy starts above it, so only the
// kept replication slot can carry a write to it into the new table; a
// write above the frontier is copied by the resumed copy itself.
func checkOutageWritesAtOrBelow(frontier int64, keys []int64) (int, error) {
	n := 0
	for _, key := range keys {
		if key <= frontier {
			n++
		}
	}
	if n == 0 {
		return 0, fmt.Errorf("%w: %d writes, all above key %d", errNoOutageWriteAtOrBelowFrontier, len(keys), frontier)
	}
	return n, nil
}

// writeAtOrBelow updates the highest key at or below frontier and deletes
// the next one down, so the outage after a copy kill holds writes only the
// kept slot can carry into the new table, whichever keys the load's random
// writes pick. It returns the keys whose write changed a row: a row the
// load deleted between the pick and the write is not written.
func writeAtOrBelow(ctx context.Context, pool *pgxpool.Pool, table testutil.WorkloadTable, frontier int64) ([]int64, error) {
	rows, err := pool.Query(ctx, `
		SELECT id
		FROM `+table.Qualified()+`
		WHERE id <= $1
		ORDER BY id DESC
		LIMIT 2`, frontier)
	if err != nil {
		return nil, fmt.Errorf("pick keys at or below %d in %s: %w", frontier, table.Qualified(), err)
	}
	picked, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return nil, fmt.Errorf("pick keys at or below %d in %s: %w", frontier, table.Qualified(), err)
	}
	statements := []string{`
		UPDATE ` + table.Qualified() + `
		SET amount = amount + 1,
			label = label || 'o',
			updated_at = now()
		WHERE id = $1`, `
		DELETE FROM ` + table.Qualified() + `
		WHERE id = $1`,
	}
	var written []int64
	for i, key := range picked {
		tag, err := pool.Exec(ctx, statements[i], key)
		if err != nil {
			return written, fmt.Errorf("write key %d of %s while the binary is down: %w", key, table.Qualified(), err)
		}
		if tag.RowsAffected() == 1 {
			written = append(written, key)
		}
	}
	return written, nil
}

// An outage whose writes all land above the frontier fails the check: the
// resumed copy carries them, so the slot is not shown to carry anything. A
// write at the frontier counts, since the save landed that key.
func TestCheckOutageWritesAtOrBelowRequiresOneWriteTheSlotMustCarry(t *testing.T) {
	const frontier = 2002
	t.Run("every write above the frontier", func(t *testing.T) {
		n, err := checkOutageWritesAtOrBelow(frontier, []int64{2003, 9000, 20001})
		require.ErrorIs(t, err, errNoOutageWriteAtOrBelowFrontier)
		assert.Zero(t, n)
	})
	t.Run("no writes", func(t *testing.T) {
		n, err := checkOutageWritesAtOrBelow(frontier, nil)
		require.ErrorIs(t, err, errNoOutageWriteAtOrBelowFrontier)
		assert.Zero(t, n)
	})
	t.Run("one write at the frontier", func(t *testing.T) {
		n, err := checkOutageWritesAtOrBelow(frontier, []int64{2003, frontier, 20001})
		require.NoError(t, err)
		assert.Equal(t, 1, n)
	})
	t.Run("writes below the frontier", func(t *testing.T) {
		n, err := checkOutageWritesAtOrBelow(frontier, []int64{1, 2001, 2001, 9000})
		require.NoError(t, err)
		assert.Equal(t, 3, n)
	})
}
