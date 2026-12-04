package loadproof_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/internal/testutil"
)

// errNoOutageWriteAtOrBelowFrontier reports a stopped copy — killed, or
// cancelled by its host — whose outage held no write at or below the
// stopped copy's saved watermark, so the resumed copy itself carried every
// write the outage held and the kept slot was not shown to carry any.
var errNoOutageWriteAtOrBelowFrontier = errors.New("no write while the run was stopped landed at or below the stopped copy's saved watermark")

// checkOutageWritesAtOrBelow counts the keys written while no run went on
// that are at or below frontier, the key the stopped copy's save had
// landed through, and requires at least one. A row at or below the
// frontier is already in the shadow, and the resumed copy starts above it,
// so only the kept replication slot can carry a write to it into the new
// table; a write above the frontier is copied by the resumed copy itself.
// The keys are the harness's own confirmed writes: the load's progress
// counter can publish a write that committed before the stop after the
// stop was recorded, so its writes are not evidence of the outage.
func checkOutageWritesAtOrBelow(frontier int64, keys []int64) (int, error) {
	n := keysAtOrBelow(frontier, keys)
	if n == 0 {
		return 0, fmt.Errorf("%w: none of the %d writes that changed a row was at or below key %d", errNoOutageWriteAtOrBelowFrontier, len(keys), frontier)
	}
	return n, nil
}

// keysAtOrBelow is how many of keys are at or below frontier.
func keysAtOrBelow(frontier int64, keys []int64) int {
	n := 0
	for _, key := range keys {
		if key <= frontier {
			n++
		}
	}
	return n
}

// checkOutageKeysJudged requires that the row oracle judged at least one of
// the keys the harness wrote during an outage: a key the load wrote after
// the swap, or whose write it never heard back from, is left out of the
// comparison, and a proof whose every outage key was left out never held
// the new table to a write only the kept slot could carry.
func checkOutageKeysJudged(written, excluded []int64) error {
	if len(written) == 0 {
		return nil
	}
	for _, key := range written {
		if !slices.Contains(excluded, key) {
			return nil
		}
	}
	return fmt.Errorf("the row oracle left out every key the harness wrote while the run was stopped (%v), so none of them was judged", written)
}

// writeAtOrBelow updates the highest key at or below frontier and deletes
// the next one down, so the outage after a stopped copy holds writes only the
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
			return written, fmt.Errorf("write key %d of %s while the run is stopped: %w", key, table.Qualified(), err)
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

// The row oracle leaves out a key the load wrote after the swap, so an
// outage key it left out was not judged. One judged key is enough; an
// outage with no harness keys has nothing to judge.
func TestCheckOutageKeysJudgedRequiresOneKeyTheOracleCompared(t *testing.T) {
	t.Run("every key left out", func(t *testing.T) {
		require.Error(t, checkOutageKeysJudged([]int64{6, 5}, []int64{2, 5, 6, 40}))
	})
	t.Run("one key judged", func(t *testing.T) {
		require.NoError(t, checkOutageKeysJudged([]int64{6, 5}, []int64{2, 6, 40}))
	})
	t.Run("no harness keys", func(t *testing.T) {
		require.NoError(t, checkOutageKeysJudged(nil, []int64{2, 6}))
	})
}
