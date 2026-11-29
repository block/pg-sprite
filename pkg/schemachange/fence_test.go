package schemachange

import (
	"testing"

	"github.com/block/pg-sprite/internal/testutil"
)

// Both reads of the fence's state run on a caller's session: the swap's by
// the source's OID, and WriteFenceStands by name on whatever pool a status
// reader or a stopped run's verdict passes, under a search_path pg-sprite
// did not set. Every function, relation, type, and operator in them is
// spelled through pg_catalog, so a planted lookalike cannot change which
// trigger they find (CO-9).
func TestWriteFenceStateReadsQualifyEveryName(t *testing.T) {
	testutil.AssertCatalogQualified(t, writeFenceStateSQL)
	testutil.AssertCatalogQualified(t, writeFenceStateByNameSQL)
}
