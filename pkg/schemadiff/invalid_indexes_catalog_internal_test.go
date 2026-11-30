package schemadiff

import (
	"testing"

	"github.com/block/pg-sprite/internal/testutil"
)

// INV: CO-9 — the invalid-index listing names every catalog relation,
// function, and operator through pg_catalog.
func TestListInvalidIndexesSQLIsCatalogQualified(t *testing.T) {
	testutil.AssertCatalogQualified(t, listInvalidIndexesSQL)
}
