package executor

import (
	"context"
	"fmt"

	"github.com/block/pg-sprite/pkg/statement"
)

// A range bound's lower side must sort below its upper side, or the server
// refuses the ATTACH as an empty range. The server orders the two sides as
// partition_rbound_cmp does: column by column, MINVALUE below any value and
// MAXVALUE above, two values under the key's operator class and collation,
// stopping at the first column that differs. Under a collation such as "C"
// that order can differ from the database's: 'a' sorts before 'M' in
// en_US and after it in "C". A proof for such a range would contradict
// itself and blame the table's rows, so the range is refused before
// anything is added.

// checkRangeOrder refuses a range bound whose lower side does not sort
// below its upper side under the key. equalPrefix is the number of leading
// columns whose two values are equal (equalRangePrefix); equality needs no
// collation, since a deterministic collation calls two values equal only
// when they are the same, and a nondeterministic one is refused earlier.
func checkRangeOrder(ctx context.Context, q querier, columns []attachKeyColumn, lower, upper []boundValue, equalPrefix int) error {
	if equalPrefix >= len(columns) {
		// rangeBoundTerms refuses a range equal on every column.
		return nil
	}
	c, lo, hi := columns[equalPrefix], lower[equalPrefix], upper[equalPrefix]
	if lo.kind != statement.BoundValue || hi.kind != statement.BoundValue {
		return checkRangeKindOrder(equalPrefix, lo.kind, hi.kind)
	}
	var below bool
	sql := "SELECT (" + lo.literal + ")" + c.orderCollate + " " + c.lt + " (" + hi.literal + ")" + c.orderCollate
	if err := q.QueryRow(ctx, sql).Scan(&below); err != nil {
		return fmt.Errorf("order the range bound's values on key column %d: %w", equalPrefix+1, err)
	}
	if !below {
		return fmt.Errorf("%w: the range bound's lower value sorts above its upper value on key column %d under the key's collation, an empty range",
			errAttachBoundUnprovable, equalPrefix+1)
	}
	return nil
}

// checkRangeKindOrder orders two sides of one key column where at least
// one is MINVALUE or MAXVALUE: the lower side must rank below the upper.
// Both MINVALUE or both MAXVALUE is equal, and checkRangeSide has made
// every later column infinite too, so the two sides are equal.
// A datum of any other kind is not ordered here; checkRangeSide refuses it.
func checkRangeKindOrder(column int, lower, upper statement.BoundDatumKind) error {
	lo, loRanked := rangeKindRank(lower)
	hi, hiRanked := rangeKindRank(upper)
	if !loRanked || !hiRanked || lo < hi {
		return nil
	}
	return fmt.Errorf("%w: the range bound's lower side does not sort below its upper side on key column %d, an empty range",
		errAttachBoundUnprovable, column+1)
}

// rangeKindRank ranks a bound datum as the server orders it: MINVALUE
// below every value, MAXVALUE above, and reports false for a datum that is
// none of the three.
func rangeKindRank(k statement.BoundDatumKind) (int, bool) {
	switch k {
	case statement.BoundMinValue:
		return -1, true
	case statement.BoundValue:
		return 0, true
	case statement.BoundMaxValue:
		return 1, true
	default:
		return 0, false
	}
}
