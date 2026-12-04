package checksum

import (
	"testing"

	"github.com/block/pg-sprite/internal/testutil"
)

// The carried-key compare confirms its ACCESS EXCLUSIVE locks from
// pg_locks inside the swap's transaction, so its every relation, function,
// cast, and operator is spelled through pg_catalog (CO-9).
func TestStilledSQLQualifiesEveryName(t *testing.T) {
	testutil.AssertCatalogQualified(t, stilledSQL)
}
