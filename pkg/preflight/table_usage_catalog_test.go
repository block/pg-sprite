package preflight

import (
	"testing"

	"github.com/block/pg-sprite/internal/testutil"
)

// The table usage read lists lock holders from pg_locks on the caller's
// pool, so its every relation, function, cast, and operator is spelled
// through pg_catalog (CO-9); TestReadTableUsageIgnoresTheSessionSearchPath
// proves the behaviour.
func TestUsageLockHoldersSQLQualifiesEveryName(t *testing.T) {
	testutil.AssertCatalogQualified(t, usageLockHoldersSQL)
}
