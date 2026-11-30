package migrate

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/block/pg-sprite/pkg/router"
)

// runsCopySwap decides whether the dry run reads the copy-and-swap route's
// preflight for a statement, so it must hand the route exactly the
// statements Run hands it: one the router sends to the copy-and-swap
// backend to execute, and one that resumes a stopped run however it routes,
// unless a force acknowledgement sends a fresh statement down the native
// attempt.
func TestRunsCopySwap(t *testing.T) {
	copySwap := router.Statement{Disposition: router.DispositionExecute, Backend: router.BackendCopyAndSwap}
	native := router.Statement{Disposition: router.DispositionExecute, Backend: router.BackendNative}
	refusedCopySwap := router.Statement{Disposition: router.DispositionRefuse, Backend: router.BackendCopyAndSwap}
	forced := Options{Force: "public.orders"}

	assert.True(t, runsCopySwap(copySwap, false, Options{}), "a statement routed to copy-and-swap takes the route")
	assert.False(t, runsCopySwap(native, false, Options{}), "a native statement does not")
	assert.False(t, runsCopySwap(refusedCopySwap, false, Options{}), "a statement the router refuses is not executed by any backend")
	assert.False(t, runsCopySwap(copySwap, false, forced), "a force acknowledgement sends a fresh statement down the native attempt")
	assert.True(t, runsCopySwap(native, true, Options{}), "a statement that resumes a stopped run takes the route however it routes")
	assert.True(t, runsCopySwap(native, true, forced), "a resume takes the route even under a force acknowledgement")
}
