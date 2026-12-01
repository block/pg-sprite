package executor

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The preview reads the catalog only for a concurrent detach, so a step that
// is not one is returned unread whatever the budget: an ADD COLUMN under a
// zero lock budget is the run's own budget refusal to make, not an error
// that names a detach. A concurrent detach under the same budget is refused
// before a session is taken. The pool is nil: neither case may touch it.
func TestPreviewDetachPartitionChecksTheBudgetOnlyForAConcurrentDetach(t *testing.T) {
	zero := Budget{StatementTimeout: 30 * time.Second}

	finalize, err := PreviewDetachPartition(t.Context(), nil, "s", "t", `
		ALTER TABLE s.t
			ADD COLUMN c int`, zero)
	require.NoError(t, err)
	assert.Empty(t, finalize, "a step that is not a detach runs as planned")

	finalize, err = PreviewDetachPartition(t.Context(), nil, "s", "t", `
		ALTER TABLE s.t
			DETACH PARTITION s.p CONCURRENTLY`, zero)
	require.Error(t, err, "the detach's budget is refused before the nil pool is used")
	assert.Empty(t, finalize)
}
