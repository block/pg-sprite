package dbconn

import (
	"testing"

	"github.com/block/pg-sprite/internal/testutil"
)

// The advisory lock reads run on whatever connection is asking: Confirm's
// is a working transaction on the caller's pool, whose search_path
// pg-sprite did not set, and LookupTableLockHolder derives the key on the
// caller's connection, so every relation, function, cast, and operator in
// them is spelled through pg_catalog (CO-9). This pins the SQL itself; the
// checkpoint store's integration test proves the behaviour under a
// lookalike text =.
func TestAdvisoryLockReadsQualifyEveryRelationFunctionCastAndOperator(t *testing.T) {
	for name, query := range map[string]string{
		"tableLockObjIDSQL":           "SELECT " + tableLockObjIDSQL,
		"tableLockHolderSQL":          tableLockHolderSQL,
		"sessionHoldsAdvisoryLockSQL": sessionHoldsAdvisoryLockSQL,
		"runLockHoldersSQL":           runLockHoldersSQL,
	} {
		t.Run(name, func(t *testing.T) {
			testutil.AssertCatalogQualified(t, query)
		})
	}
}
