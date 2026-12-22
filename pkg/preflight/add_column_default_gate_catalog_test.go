package preflight

import (
	"testing"

	"github.com/block/pg-sprite/internal/testutil"
)

// The read that decides whether a probe may evaluate a default runs on the
// caller's pool, so every relation, function, cast, and operator it names,
// in the fragments it shares with the probe's other reads too, is spelled
// through pg_catalog (CO-9).
func TestDefaultSafeToEvaluateQueryQualifiesEveryName(t *testing.T) {
	testutil.AssertCatalogQualified(t, defaultSafeToEvaluateQuery)
}
