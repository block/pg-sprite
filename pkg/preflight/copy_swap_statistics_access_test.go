package preflight_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/block/pg-sprite/pkg/preflight"
)

// The statistics access check judges the role the swap runs as, which only
// a copy-and-swap proof carries: a zero proof is refused before any read,
// so the nil pool is never touched, and the error is no privilege refusal.
func TestCheckCopySwapStatisticsAccessRefusesAProofBelowTheCopySwapTier(t *testing.T) {
	err := preflight.CheckCopySwapStatisticsAccess(t.Context(), nil, "app", "orders", preflight.PrivilegedRole{})
	require.Error(t, err)
	var privErr *preflight.PrivilegeError
	assert.NotErrorAs(t, err, &privErr)
}
