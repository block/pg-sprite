package executor

import (
	"testing"

	"github.com/block/pg-sprite/internal/testutil"
)

// The lock holder wait reads pg_locks on the caller's pool, so its every
// relation, function, cast, and operator is spelled through pg_catalog
// (CO-9).
func TestConflictingLockHoldersSQLQualifiesEveryName(t *testing.T) {
	testutil.AssertCatalogQualified(t, conflictingLockHoldersSQL)
}
