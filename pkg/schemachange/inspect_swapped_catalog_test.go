package schemachange

import (
	"testing"

	"github.com/block/pg-sprite/internal/testutil"
)

// The swapped-table read checks pg_locks for a swap still committing on
// the caller's pool, so its every relation, function, cast, and operator
// is spelled through pg_catalog (CO-9).
func TestSwapInFlightSQLQualifiesEveryName(t *testing.T) {
	testutil.AssertCatalogQualified(t, swapInFlightSQL)
}
